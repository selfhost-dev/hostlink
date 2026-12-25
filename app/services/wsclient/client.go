package wsclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hostlink/app/services/localtaskstore"
	"hostlink/internal/telemetry"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"hostlink/app/services/agentstate"
	"hostlink/app/services/requestsigner"
	"hostlink/domain/task"
	"hostlink/internal/wsprotocol"
)

var ErrAgentNotRegistered = errors.New("agent not registered: missing agent ID")

type Dialer interface {
	Dial(ctx context.Context, url string, headers http.Header) (Conn, error)
}

type Conn interface {
	WriteEnvelope(ctx context.Context, env wsprotocol.Envelope) error
	ReadEnvelope(ctx context.Context) (wsprotocol.Envelope, error)
	Ping(ctx context.Context) error
	Close() error
}

type SleepFunc func(context.Context, time.Duration) error

// TaskEnqueuer queues a delivered task for the runner; queued is false when the runner already
// held its task ID.
type TaskEnqueuer interface {
	TryEnqueue(context.Context, task.Task) (queued bool, err error)
}

type DeliveryCoordinator interface {
	SetSessionDeliveryEnabled(bool)
	MarkSessionInactive()
}

type Config struct {
	URL                 string
	AgentState          *agentstate.AgentState
	PrivateKeyPath      string
	Dialer              Dialer
	ReconnectMin        time.Duration
	ReconnectMax        time.Duration
	PingInterval        time.Duration
	SleepFunc           SleepFunc
	ResultOutbox        localtaskstore.ResultOutbox
	ReceiptStore        localtaskstore.ReceiptStore
	RecoveryStore       localtaskstore.RecoveryStore
	TaskEnqueuer        TaskEnqueuer
	RunningTasks        RunningTaskLister
	TaskSnapshotGate    func() string
	ResultsEnabled      bool
	DeliveryEnabled     bool
	DeliveryCoordinator DeliveryCoordinator
}

type Client struct {
	url          string
	agentID      string
	signer       *requestsigner.RequestSigner
	dialer       Dialer
	reconnectMin time.Duration
	reconnectMax time.Duration
	pingInterval time.Duration
	sleep        SleepFunc

	mu                  sync.RWMutex
	writeMu             sync.Mutex
	enqueueMu           sync.Mutex
	enqueued            map[attemptKey]struct{}
	active              bool
	lastAck             *wsprotocol.AckPayload
	conn                Conn
	outbox              localtaskstore.ResultOutbox
	receipts            localtaskstore.ReceiptStore
	recovery            localtaskstore.RecoveryStore
	enqueuer            TaskEnqueuer
	running             RunningTaskLister
	snapshotGate        func() string
	resultsEnabled      bool
	deliveryEnabled     bool
	deliveryCoordinator DeliveryCoordinator
}

func New(cfg Config) (*Client, error) {
	if cfg.AgentState == nil {
		return nil, ErrAgentNotRegistered
	}
	agentID := cfg.AgentState.GetAgentID()
	if agentID == "" {
		return nil, ErrAgentNotRegistered
	}
	signer, err := requestsigner.New(cfg.PrivateKeyPath, agentID)
	if err != nil {
		return nil, fmt.Errorf("create request signer: %w", err)
	}
	if cfg.Dialer == nil {
		cfg.Dialer = DefaultDialer{}
	}
	if cfg.ReconnectMin == 0 {
		cfg.ReconnectMin = time.Second
	}
	if cfg.ReconnectMax == 0 {
		cfg.ReconnectMax = 5 * time.Minute
	}
	if cfg.PingInterval == 0 {
		cfg.PingInterval = 30 * time.Second
	}
	if cfg.SleepFunc == nil {
		cfg.SleepFunc = sleepContext
	}

	return &Client{
		url:                 cfg.URL,
		agentID:             agentID,
		signer:              signer,
		dialer:              cfg.Dialer,
		reconnectMin:        cfg.ReconnectMin,
		reconnectMax:        cfg.ReconnectMax,
		pingInterval:        cfg.PingInterval,
		sleep:               cfg.SleepFunc,
		outbox:              cfg.ResultOutbox,
		receipts:            cfg.ReceiptStore,
		recovery:            cfg.RecoveryStore,
		enqueuer:            cfg.TaskEnqueuer,
		running:             cfg.RunningTasks,
		snapshotGate:        cfg.TaskSnapshotGate,
		resultsEnabled:      cfg.ResultsEnabled,
		deliveryEnabled:     cfg.DeliveryEnabled,
		deliveryCoordinator: cfg.DeliveryCoordinator,
	}, nil
}

func (c *Client) Start(ctx context.Context) error {
	backoff := c.reconnectMin
	attempt := 0
	for {
		if ctx.Err() != nil {
			return nil
		}
		attempt++
		if attempt > 1 {
			telemetry.Metric("hostlink.agent_ws.reconnect.attempts", 1, map[string]any{"agent_id": c.agentID, "attempt": attempt})
		}

		err := c.runOnce(ctx)
		c.setActive(false)
		if ctx.Err() != nil {
			return nil
		}
		if err == nil {
			backoff = c.reconnectMin
			continue
		}

		delay := jitter(backoff)
		if err := c.sleep(ctx, delay); err != nil {
			return nil
		}
		backoff *= 2
		if backoff > c.reconnectMax {
			backoff = c.reconnectMax
		}
	}
}

func (c *Client) IsActive() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.active
}

func (c *Client) LastAck() *wsprotocol.AckPayload {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.lastAck == nil {
		return nil
	}
	ack := *c.lastAck
	return &ack
}

func (c *Client) runOnce(ctx context.Context) error {
	// The upgrade is a GET with no body; sign the request line the control
	// plane will verify (#4113).
	path := "/"
	if parsed, err := url.Parse(c.url); err == nil && parsed.Path != "" {
		path = parsed.Path
	}
	headers, err := c.signer.SignHeaders(http.MethodGet, path)
	if err != nil {
		return err
	}
	conn, err := c.dialer.Dial(ctx, c.url, headers)
	if err != nil {
		return err
	}
	c.setConn(conn)
	defer conn.Close()
	defer c.setConn(nil)

	hello := c.buildHello()
	if err := c.writeEnvelope(ctx, conn, hello); err != nil {
		return err
	}

	readErr := make(chan error, 1)
	go func() { readErr <- c.readLoop(ctx, conn, hello.MessageID) }()

	if c.pingInterval <= 0 {
		return <-readErr
	}
	ticker := time.NewTicker(c.pingInterval)
	defer ticker.Stop()

	for {
		select {
		case err := <-readErr:
			return err
		case <-ticker.C:
			if err := c.ping(ctx, conn); err != nil {
				_ = conn.Close()
				return err
			}
		case <-ctx.Done():
			return nil
		}
	}
}

func (c *Client) readLoop(ctx context.Context, conn Conn, helloMessageID string) error {
	for {
		env, err := conn.ReadEnvelope(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if err := env.Validate(c.agentID); err != nil {
			return err
		}

		switch env.Type {
		case wsprotocol.TypeAgentHelloAck:
			helloAck, err := wsprotocol.DecodePayload[wsprotocol.HelloAckPayload](env)
			if err != nil {
				return err
			}
			if helloAck.AckedMessageID == helloMessageID {
				if err := c.applyHelloAckLocalState(helloAck); err != nil {
					return err
				}
				c.setActive(true)
				telemetry.Event("hostlink.agent_ws.session.activated", map[string]any{
					"agent_id":         c.agentID,
					"delivery_enabled": c.deliveryEnabled && helloAck.DeliveryEnabled,
					"acked_message_id": helloAck.AckedMessageID,
				})
				telemetry.Metric("hostlink.agent_ws.connections.opened", 1, map[string]any{"agent_id": c.agentID})
				telemetry.Metric("hostlink.agent_ws.connection.active", 1, map[string]any{"agent_id": c.agentID})
				if c.deliveryCoordinator != nil {
					c.deliveryCoordinator.SetSessionDeliveryEnabled(c.deliveryEnabled && helloAck.DeliveryEnabled)
				}
				if helloAck.HasReconciliationDirectives() {
					if err := c.replayRequestedOutput(ctx, conn, helloAck.OutputReplay); err != nil {
						return err
					}
				} else {
					if err := c.replayUnacked(ctx, conn); err != nil {
						return err
					}
				}
			}
			ack := wsprotocol.AckPayload{AckedMessageID: helloAck.AckedMessageID, AckedType: helloAck.AckedType}
			c.setLastAck(&ack)
		case wsprotocol.TypeAck:
			ack, err := wsprotocol.DecodePayload[wsprotocol.AckPayload](env)
			if err != nil {
				return err
			}
			if c.outbox != nil && ack.AckedMessageID != "" {
				message, found, err := c.outbox.UnackedMessage(ack.AckedMessageID)
				if err != nil {
					return err
				}
				if err := c.outbox.AckMessage(ack.AckedMessageID); err != nil {
					return err
				}
				if found {
					telemetry.Event("hostlink.agent_ws.outbox.acknowledged", map[string]any{
						"agent_id":             c.agentID,
						"task_id":              message.TaskID,
						"execution_attempt_id": message.ExecutionAttemptID,
						"acked_message_id":     ack.AckedMessageID,
						"acked_type":           string(ack.AckedType),
					})
				}
			}
			c.setLastAck(&ack)
		case wsprotocol.TypeError:
			payload, err := wsprotocol.DecodePayload[wsprotocol.ErrorPayload](env)
			if err != nil {
				return err
			}
			if payload.Retryable {
				if err := c.handleRetryableError(ctx, conn, payload); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("websocket protocol error: %s", env.MessageID)
		case wsprotocol.TypeTaskDeliver:
			if err := c.receiveTaskDeliver(ctx, conn, env); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported inbound websocket message type: %s", env.Type)
		}
	}
}

func (c *Client) receiveTaskDeliver(ctx context.Context, conn Conn, env wsprotocol.Envelope) error {
	if !c.deliveryEnabled {
		return fmt.Errorf("websocket task delivery is disabled locally")
	}
	if c.receipts == nil {
		return fmt.Errorf("receipt store is not configured")
	}
	payload, err := wsprotocol.DecodePayload[wsprotocol.TaskDeliverPayload](env)
	if err != nil {
		return err
	}
	if err := payload.Validate(); err != nil {
		return err
	}

	previous, err := c.receipts.TaskState(env.TaskID, env.ExecutionAttemptID)
	if err != nil {
		return err
	}
	if previous.Exists {
		c.emitDuplicateDeliveryTelemetry(env, previous.Status)
	}
	if _, err := c.receipts.RecordReceived(localtaskstore.TaskReceipt{
		TaskID:             env.TaskID,
		ExecutionAttemptID: env.ExecutionAttemptID,
	}); err != nil {
		return err
	}
	if previous.Exists && previous.Status == localtaskstore.TaskStatusRunning {
		return c.writeEnvelope(ctx, conn, c.buildTaskStateEnvelope(wsprotocol.TypeTaskStarted, env.TaskID, env.ExecutionAttemptID))
	}
	if previous.Exists && (previous.Status == localtaskstore.TaskStatusFinal || previous.Status == localtaskstore.TaskStatusInterrupted) {
		replayed, err := c.replayTaskFinal(ctx, conn, env.TaskID, env.ExecutionAttemptID)
		if err != nil {
			return err
		}
		if replayed {
			return nil
		}
	}
	if err := c.writeEnvelope(ctx, conn, c.buildTaskStateEnvelope(wsprotocol.TypeTaskReceived, env.TaskID, env.ExecutionAttemptID)); err != nil {
		return err
	}
	if c.enqueuer == nil {
		return nil
	}
	claimed, err := c.claimEnqueue(env.TaskID, env.ExecutionAttemptID)
	if err != nil || !claimed {
		return err
	}
	queued, err := c.enqueuer.TryEnqueue(ctx, task.Task{
		ID:                 env.TaskID,
		ExecutionAttemptID: env.ExecutionAttemptID,
		Command:            payload.Command,
		SealedEnv:          payload.SealedEnv,
		Status:             "pending",
		Priority:           payload.Priority,
	})
	if !queued {
		c.releaseEnqueue(env.TaskID, env.ExecutionAttemptID)
	}
	return err
}

func (c *Client) emitDuplicateDeliveryTelemetry(env wsprotocol.Envelope, state string) {
	telemetry.Event("hostlink.agent_ws.task.deliver.duplicate", map[string]any{
		"agent_id":             c.agentID,
		"task_id":              env.TaskID,
		"execution_attempt_id": env.ExecutionAttemptID,
		"state":                state,
	})
	telemetry.Metric("hostlink.agent_ws.delivery.duplicates", 1, map[string]any{
		"agent_id":             c.agentID,
		"task_id":              env.TaskID,
		"execution_attempt_id": env.ExecutionAttemptID,
	})
}

func (c *Client) replayTaskFinal(ctx context.Context, conn Conn, taskID, executionAttemptID string) (bool, error) {
	if c.outbox == nil {
		return false, nil
	}
	messages, err := c.outbox.UnackedMessages()
	if err != nil {
		return false, err
	}
	for _, message := range messages {
		if message.TaskID == taskID && message.ExecutionAttemptID == executionAttemptID && message.Type == localtaskstore.OutboxMessageTypeFinal {
			return true, c.resendOutboxMessage(ctx, conn, message, "duplicate_delivery")
		}
	}
	return false, nil
}

func (c *Client) SendOutput(ctx context.Context, chunk localtaskstore.OutputChunk) error {
	if !c.resultsEnabled {
		return fmt.Errorf("websocket result channel is disabled")
	}
	if c.outbox == nil {
		return fmt.Errorf("result outbox is not configured")
	}
	if err := c.outbox.AppendOutputChunk(chunk); err != nil {
		return err
	}
	message := localtaskstore.OutboxMessage{
		MessageID:          chunk.MessageID,
		TaskID:             chunk.TaskID,
		ExecutionAttemptID: chunk.ExecutionAttemptID,
		Type:               localtaskstore.OutboxMessageTypeOutput,
		Stream:             chunk.Stream,
		Sequence:           chunk.Sequence,
		Payload:            chunk.Payload,
		ByteCount:          chunk.ByteCount,
	}
	if shouldDropOutputForChaos(chunk.Sequence) {
		telemetry.Event("hostlink.agent_ws.chaos.output_dropped", map[string]any{
			"agent_id":             c.agentID,
			"task_id":              chunk.TaskID,
			"execution_attempt_id": chunk.ExecutionAttemptID,
			"message_id":           chunk.MessageID,
			"sequence":             chunk.Sequence,
		})
		return nil
	}
	if err := c.sendIfActive(ctx, envelopeFromOutboxMessage(c.agentID, message)); err != nil {
		return err
	}
	if chaosEnabled("HOSTLINK_WS_CHAOS_DUPLICATE_OUTPUT") {
		return c.sendIfActive(ctx, envelopeFromOutboxMessage(c.agentID, message))
	}
	return nil
}

func (c *Client) SendFinal(ctx context.Context, result localtaskstore.FinalResult) error {
	if !c.resultsEnabled {
		return fmt.Errorf("websocket result channel is disabled")
	}
	if c.outbox == nil {
		return fmt.Errorf("result outbox is not configured")
	}
	if err := c.outbox.RecordFinal(result); err != nil {
		return err
	}
	err := c.sendIfActive(ctx, envelopeFromOutboxMessage(c.agentID, localtaskstore.OutboxMessage{
		MessageID:          result.MessageID,
		TaskID:             result.TaskID,
		ExecutionAttemptID: result.ExecutionAttemptID,
		Type:               localtaskstore.OutboxMessageTypeFinal,
		Payload:            result.Payload,
		ByteCount:          int64(len(result.Payload)),
	}))
	if err != nil {
		return err
	}
	if !c.IsActive() {
		return fmt.Errorf("websocket result channel is inactive")
	}
	return nil
}

func (c *Client) SendStarted(ctx context.Context, receipt localtaskstore.TaskReceipt) error {
	if !c.deliveryEnabled {
		return nil
	}
	if c.receipts == nil {
		return fmt.Errorf("receipt store cannot record started state")
	}
	if err := c.recordStarted(receipt.TaskID, receipt.ExecutionAttemptID); err != nil {
		return err
	}
	return c.sendIfActive(ctx, c.buildTaskStateEnvelope(wsprotocol.TypeTaskStarted, receipt.TaskID, receipt.ExecutionAttemptID))
}

// RecordStarted records the attempt as running without telling the server: the task runner
// calls it before it launches the script, and SendStarted once the script runs (selfhost #7814).
func (c *Client) RecordStarted(ctx context.Context, receipt localtaskstore.TaskReceipt) error {
	if !c.deliveryEnabled {
		return nil
	}
	if c.receipts == nil {
		return fmt.Errorf("receipt store cannot record started state")
	}
	return c.recordStarted(receipt.TaskID, receipt.ExecutionAttemptID)
}

func (c *Client) buildTaskStateEnvelope(messageType wsprotocol.MessageType, taskID, executionAttemptID string) wsprotocol.Envelope {
	return wsprotocol.Envelope{
		ProtocolVersion:    wsprotocol.ProtocolVersion,
		MessageID:          fmt.Sprintf("msg_%s_%s_%d", taskID, messageType, time.Now().UnixNano()),
		Type:               messageType,
		AgentID:            c.agentID,
		TaskID:             taskID,
		ExecutionAttemptID: executionAttemptID,
		SentAt:             time.Now().UTC().Format(time.RFC3339),
		Payload:            map[string]any{},
	}
}

func (c *Client) setActive(active bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	wasActive := c.active
	c.active = active
	if wasActive && !active && c.deliveryCoordinator != nil {
		c.deliveryCoordinator.MarkSessionInactive()
	}
	if wasActive && !active {
		telemetry.Event("hostlink.agent_ws.session.disconnected", map[string]any{"agent_id": c.agentID})
		telemetry.Metric("hostlink.agent_ws.connections.closed", 1, map[string]any{"agent_id": c.agentID})
		telemetry.Metric("hostlink.agent_ws.connection.active", 0, map[string]any{"agent_id": c.agentID})
	}
}

func (c *Client) setConn(conn Conn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.conn = conn
}

func (c *Client) setLastAck(ack *wsprotocol.AckPayload) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastAck = ack
}

func payloadFromValue(value any) map[string]any {
	data, _ := json.Marshal(value)
	var payload map[string]any
	_ = json.Unmarshal(data, &payload)
	if payload == nil {
		return map[string]any{}
	}
	return payload
}

func formatTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}

func (c *Client) sendIfActive(ctx context.Context, env wsprotocol.Envelope) error {
	c.mu.RLock()
	conn := c.conn
	active := c.active
	c.mu.RUnlock()
	if conn == nil || !active {
		return nil
	}
	return c.writeEnvelope(ctx, conn, env)
}

func (c *Client) writeEnvelope(ctx context.Context, conn Conn, env wsprotocol.Envelope) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return conn.WriteEnvelope(ctx, env)
}

func (c *Client) ping(ctx context.Context, conn Conn) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return conn.Ping(ctx)
}

func envelopeFromOutboxMessage(agentID string, message localtaskstore.OutboxMessage) wsprotocol.Envelope {
	now := time.Now().UTC().Format(time.RFC3339)
	if message.Type == localtaskstore.OutboxMessageTypeOutput {
		sequence := int(message.Sequence)
		return wsprotocol.Envelope{
			ProtocolVersion:    wsprotocol.ProtocolVersion,
			MessageID:          message.MessageID,
			Type:               wsprotocol.TypeTaskOutput,
			AgentID:            agentID,
			TaskID:             message.TaskID,
			ExecutionAttemptID: message.ExecutionAttemptID,
			Sequence:           &sequence,
			SentAt:             now,
			Payload: map[string]any{
				"stream":     message.Stream,
				"data":       message.Payload,
				"byte_count": message.ByteCount,
			},
		}
	}

	payload := map[string]any{}
	if message.Payload != "" {
		_ = json.Unmarshal([]byte(message.Payload), &payload)
	}
	return wsprotocol.Envelope{
		ProtocolVersion:    wsprotocol.ProtocolVersion,
		MessageID:          message.MessageID,
		Type:               wsprotocol.TypeTaskFinal,
		AgentID:            agentID,
		TaskID:             message.TaskID,
		ExecutionAttemptID: message.ExecutionAttemptID,
		SentAt:             now,
		Payload:            payload,
	}
}

func protocolMessageTypeForOutboxMessage(message localtaskstore.OutboxMessage) wsprotocol.MessageType {
	if message.Type == localtaskstore.OutboxMessageTypeOutput {
		return wsprotocol.TypeTaskOutput
	}

	return wsprotocol.TypeTaskFinal
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func chaosEnabled(name string) bool {
	return strings.EqualFold(os.Getenv(name), "true") || os.Getenv(name) == "1"
}

func shouldDropOutputForChaos(sequence int64) bool {
	raw := strings.TrimSpace(os.Getenv("HOSTLINK_WS_CHAOS_DROP_OUTPUT_SEQUENCE"))
	if raw == "" {
		return false
	}
	dropSequence, err := strconv.ParseInt(raw, 10, 64)
	return err == nil && dropSequence == sequence
}

func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	delta := d / 4
	if delta <= 0 {
		return d
	}
	return d - delta + time.Duration(rand.Int64N(int64(delta*2)))
}

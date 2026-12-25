package wsclient

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"hostlink/app/services/localtaskstore"
	"hostlink/domain/task"
	"hostlink/internal/telemetry/telemetrytest"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"hostlink/app/services/agentstate"
	"hostlink/internal/wsprotocol"
)

type clientOption func(*Config)

func newTestClient(t *testing.T, dialer Dialer, opts ...clientOption) *Client {
	t.Helper()
	state := agentstate.New(t.TempDir())
	if err := state.SetAgentID("agent_ws_test"); err != nil {
		t.Fatalf("set agent ID: %v", err)
	}
	cfg := Config{
		URL:             "ws://example.test/api/v1/agents/ws",
		AgentState:      state,
		PrivateKeyPath:  saveTestPrivateKey(t, t.TempDir()),
		Dialer:          dialer,
		ReconnectMin:    time.Millisecond,
		ReconnectMax:    10 * time.Millisecond,
		PingInterval:    time.Hour,
		ResultsEnabled:  true,
		DeliveryEnabled: true,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	client, err := New(cfg)
	if err != nil {
		t.Fatalf("New client: %v", err)
	}
	return client
}

func WithSleepFunc(fn SleepFunc) clientOption {
	return func(cfg *Config) { cfg.SleepFunc = fn }
}

func WithPingInterval(d time.Duration) clientOption {
	return func(cfg *Config) { cfg.PingInterval = d }
}

func WithResultOutbox(outbox localtaskstore.ResultOutbox) clientOption {
	return func(cfg *Config) { cfg.ResultOutbox = outbox }
}

func WithReceiptStore(store localtaskstore.ReceiptStore) clientOption {
	return func(cfg *Config) { cfg.ReceiptStore = store }
}

func WithTaskEnqueuer(enqueuer TaskEnqueuer) clientOption {
	return func(cfg *Config) { cfg.TaskEnqueuer = enqueuer }
}

func WithResultsEnabled(enabled bool) clientOption {
	return func(cfg *Config) { cfg.ResultsEnabled = enabled }
}

func WithDeliveryEnabled(enabled bool) clientOption {
	return func(cfg *Config) { cfg.DeliveryEnabled = enabled }
}

func WithDeliveryCoordinator(coordinator DeliveryCoordinator) clientOption {
	return func(cfg *Config) { cfg.DeliveryCoordinator = coordinator }
}

type fakeDialer struct {
	mu      sync.Mutex
	conn    *fakeConn
	conns   []*fakeConn
	headers http.Header
	calls   int
}

func (d *fakeDialer) Dial(ctx context.Context, url string, headers http.Header) (Conn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	d.headers = headers.Clone()
	if len(d.conns) > 0 {
		conn := d.conns[0]
		d.conns = d.conns[1:]
		return conn, nil
	}
	return d.conn, nil
}

type fakeConn struct {
	readCh  chan wsprotocol.Envelope
	readErr chan error
	writeCh chan wsprotocol.Envelope
	pingErr error
	mu      sync.Mutex
	closedV bool
}

func newFakeConn() *fakeConn {
	return &fakeConn{
		readCh:  make(chan wsprotocol.Envelope, 4),
		readErr: make(chan error, 4),
		writeCh: make(chan wsprotocol.Envelope, 4),
	}
}

func (c *fakeConn) WriteEnvelope(ctx context.Context, env wsprotocol.Envelope) error {
	select {
	case c.writeCh <- env:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *fakeConn) ReadEnvelope(ctx context.Context) (wsprotocol.Envelope, error) {
	select {
	case env := <-c.readCh:
		return env, nil
	case err := <-c.readErr:
		return wsprotocol.Envelope{}, err
	case <-ctx.Done():
		return wsprotocol.Envelope{}, ctx.Err()
	}
}

func (c *fakeConn) Ping(ctx context.Context) error {
	return c.pingErr
}

func (c *fakeConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closedV = true
	return nil
}

func (c *fakeConn) closed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closedV
}

func (c *fakeConn) waitForWrite(t *testing.T) wsprotocol.Envelope {
	t.Helper()
	select {
	case env := <-c.writeCh:
		return env
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for written envelope")
		return wsprotocol.Envelope{}
	}
}

func payloadMap(t *testing.T, value any) map[string]any {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	return payload
}

func waitFor(t *testing.T, check func() bool, description string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func ackEnvelope(messageID, ackedMessageID string, ackedType wsprotocol.MessageType) wsprotocol.Envelope {
	return wsprotocol.Envelope{
		ProtocolVersion: wsprotocol.ProtocolVersion,
		MessageID:       messageID,
		Type:            wsprotocol.TypeAck,
		AgentID:         "agent_ws_test",
		SentAt:          time.Now().UTC().Format(time.RFC3339),
		Payload: map[string]any{
			"acked_message_id": ackedMessageID,
			"acked_type":       string(ackedType),
		},
	}
}

func helloAckEnvelope(ackedMessageID string) wsprotocol.Envelope {
	return wsprotocol.Envelope{
		ProtocolVersion: wsprotocol.ProtocolVersion,
		MessageID:       "msg_hello_ack",
		Type:            wsprotocol.TypeAgentHelloAck,
		AgentID:         "agent_ws_test",
		SentAt:          time.Now().UTC().Format(time.RFC3339),
		Payload: payloadMapForTest(wsprotocol.BuildAck(wsprotocol.AckOptions{
			AckedMessageID: ackedMessageID,
			AckedType:      wsprotocol.TypeAgentHello,
		})),
	}
}

func helloAckEnvelopeWithDirectives(ackedMessageID string, payload wsprotocol.HelloAckPayload) wsprotocol.Envelope {
	payload.AckedMessageID = ackedMessageID
	payload.AckedType = wsprotocol.TypeAgentHello
	return wsprotocol.Envelope{
		ProtocolVersion: wsprotocol.ProtocolVersion,
		MessageID:       "msg_hello_ack",
		Type:            wsprotocol.TypeAgentHelloAck,
		AgentID:         "agent_ws_test",
		SentAt:          time.Now().UTC().Format(time.RFC3339),
		Payload:         payloadMapForTest(payload),
	}
}

func deliverEnvelope(messageID, taskID, attemptID, command string, priority int) wsprotocol.Envelope {
	return wsprotocol.Envelope{
		ProtocolVersion:    wsprotocol.ProtocolVersion,
		MessageID:          messageID,
		Type:               wsprotocol.TypeTaskDeliver,
		AgentID:            "agent_ws_test",
		TaskID:             taskID,
		ExecutionAttemptID: attemptID,
		SentAt:             time.Now().UTC().Format(time.RFC3339),
		Payload: map[string]any{
			"command":  command,
			"priority": priority,
		},
	}
}

func payloadMapForTest(value any) map[string]any {
	data, _ := json.Marshal(value)
	var payload map[string]any
	_ = json.Unmarshal(data, &payload)
	return payload
}

// fakeTaskEnqueuer records every TryEnqueue call. It fails each with enqueue when set, and
// reports the next inFlight calls as not queued (the task ID already in flight).
type fakeTaskEnqueuer struct {
	mu       sync.Mutex
	queued   []task.Task
	enqueue  error
	inFlight int
}

func (f *fakeTaskEnqueuer) TryEnqueue(ctx context.Context, t task.Task) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queued = append(f.queued, t)
	if f.enqueue != nil {
		return false, f.enqueue
	}
	if f.inFlight > 0 {
		f.inFlight--
		return false, nil
	}
	return true, nil
}

func (f *fakeTaskEnqueuer) tasks() []task.Task {
	f.mu.Lock()
	defer f.mu.Unlock()
	tasks := make([]task.Task, len(f.queued))
	copy(tasks, f.queued)
	return tasks
}

func newClientTestStore(t *testing.T) *localtaskstore.Store {
	t.Helper()
	return openClientTestStoreAt(t, filepath.Join(t.TempDir(), "task_store.db"))
}

func openClientTestStoreAt(t *testing.T, path string) *localtaskstore.Store {
	t.Helper()
	store, err := localtaskstore.New(localtaskstore.Config{
		Path:                 path,
		SpoolCapBytes:        1024 * 1024,
		TerminalReserveBytes: 1024,
	})
	if err != nil {
		t.Fatalf("open local task store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func requireWrittenType(t *testing.T, conn *fakeConn, want wsprotocol.MessageType) {
	t.Helper()
	if got := conn.waitForWrite(t); got.Type != want {
		t.Fatalf("written envelope = %#v, want type %q", got, want)
	}
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func intValuePtr(value int) *int {
	return &value
}

func telemetryEntries(t *testing.T, path string) []map[string]any {
	t.Helper()
	return telemetrytest.ReadEntries(t, path)
}

func findTelemetryEntry(entries []map[string]any, match func(map[string]any) bool) map[string]any {
	return telemetrytest.FindEntry(entries, match)
}

func saveTestPrivateKey(t *testing.T, dir string) string {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	keyPath := filepath.Join(dir, "agent.key")
	file, err := os.Create(keyPath)
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	defer file.Close()
	if err := pem.Encode(file, &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(privateKey)}); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return keyPath
}

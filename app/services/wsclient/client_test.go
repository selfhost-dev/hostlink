package wsclient

import (
	"context"
	"errors"
	"hostlink/app/services/rollout"
	"path/filepath"
	"testing"
	"time"

	"hostlink/app/services/agentstate"
	"hostlink/internal/wsprotocol"
)

func TestClientSendsHelloAndMarksActiveAfterHelloAck(t *testing.T) {
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer)

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	written := conn.waitForWrite(t)
	if written.Type != wsprotocol.TypeAgentHello {
		t.Fatalf("written type = %q, want %q", written.Type, wsprotocol.TypeAgentHello)
	}
	if written.AgentID != "agent_ws_test" {
		t.Fatalf("written agent_id = %q", written.AgentID)
	}
	for _, key := range []string{"running_task", "received_not_started", "unacked_finals", "unacked_output", "spool_status", "client_version", "capabilities"} {
		if _, ok := written.Payload[key]; !ok {
			t.Fatalf("hello payload missing key %q", key)
		}
	}

	conn.readCh <- wsprotocol.Envelope{
		ProtocolVersion: wsprotocol.ProtocolVersion,
		MessageID:       "msg_ack",
		Type:            wsprotocol.TypeAgentHelloAck,
		AgentID:         "agent_ws_test",
		SentAt:          time.Now().UTC().Format(time.RFC3339),
		Payload: payloadMap(t, wsprotocol.BuildAck(wsprotocol.AckOptions{
			AckedMessageID: written.MessageID,
			AckedType:      wsprotocol.TypeAgentHello,
		})),
	}

	waitFor(t, func() bool { return client.IsActive() }, "client to become active")
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientHelloPayloadAdvertisesRolloutCapabilities(t *testing.T) {
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithResultsEnabled(true), WithDeliveryEnabled(false))

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	written := conn.waitForWrite(t)
	capabilities, ok := written.Payload["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities = %#v", written.Payload["capabilities"])
	}
	if capabilities["results_enabled"] != true || capabilities["delivery_enabled"] != false {
		t.Fatalf("capabilities = %#v", capabilities)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientHelloAckUpdatesPollingCoordinator(t *testing.T) {
	now := time.Date(2026, 4, 28, 12, 0, 0, 0, time.UTC)
	coordinator := rollout.NewCoordinatorWithClock(true, 5*time.Second, func() time.Time { return now })
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithDeliveryEnabled(true), WithDeliveryCoordinator(coordinator))

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	hello := conn.waitForWrite(t)
	conn.readCh <- helloAckEnvelopeWithDirectives(hello.MessageID, wsprotocol.HelloAckPayload{DeliveryEnabled: true})
	waitFor(t, func() bool { return !coordinator.ShouldPoll() }, "polling to pause after delivery-enabled hello ack")

	conn.readErr <- errors.New("server closed")
	waitFor(t, func() bool { return !client.IsActive() }, "client to mark inactive after disconnect")
	if coordinator.ShouldPoll() {
		t.Fatal("polling resumed before fallback threshold elapsed")
	}
	now = now.Add(6 * time.Second)
	if !coordinator.ShouldPoll() {
		t.Fatal("polling did not resume after fallback threshold elapsed")
	}
}

func TestClientReconnectAttemptEmitsTelemetry(t *testing.T) {
	telemetryPath := filepath.Join(t.TempDir(), "hostlink-ws-telemetry.jsonl")
	t.Setenv("HOSTLINK_WS_TELEMETRY_PATH", telemetryPath)
	first := newFakeConn()
	second := newFakeConn()
	dialer := &fakeDialer{conns: []*fakeConn{first, second}}
	sleeps := make(chan time.Duration, 2)
	client := newTestClient(t, dialer, WithSleepFunc(func(ctx context.Context, d time.Duration) error {
		sleeps <- d
		return nil
	}))

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	first.waitForWrite(t)
	first.readErr <- errors.New("server closed")
	select {
	case <-sleeps:
	case <-time.After(time.Second):
		t.Fatal("expected reconnect backoff sleep")
	}
	second.waitForWrite(t)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}

	entries := telemetryEntries(t, telemetryPath)
	reconnectMetric := findTelemetryEntry(entries, func(entry map[string]any) bool {
		return entry["metric_name"] == "hostlink.agent_ws.reconnect.attempts"
	})
	if reconnectMetric["agent_id"] != "agent_ws_test" {
		t.Fatalf("reconnect metric = %#v", reconnectMetric)
	}
}

func TestClientSessionLifecycleEmitsTelemetry(t *testing.T) {
	telemetryPath := filepath.Join(t.TempDir(), "hostlink-ws-telemetry.jsonl")
	t.Setenv("HOSTLINK_WS_TELEMETRY_PATH", telemetryPath)
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer)

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	hello := conn.waitForWrite(t)
	conn.readCh <- helloAckEnvelope(hello.MessageID)
	waitFor(t, func() bool { return client.IsActive() }, "client to become active")
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}

	entries := telemetryEntries(t, telemetryPath)
	activated := findTelemetryEntry(entries, func(entry map[string]any) bool {
		return entry["event"] == "hostlink.agent_ws.session.activated"
	})
	opened := findTelemetryEntry(entries, func(entry map[string]any) bool {
		return entry["metric_name"] == "hostlink.agent_ws.connections.opened"
	})
	connected := findTelemetryEntry(entries, func(entry map[string]any) bool {
		return entry["metric_name"] == "hostlink.agent_ws.connection.active" && entry["value"] == float64(1)
	})
	disconnected := findTelemetryEntry(entries, func(entry map[string]any) bool {
		return entry["event"] == "hostlink.agent_ws.session.disconnected"
	})
	closed := findTelemetryEntry(entries, func(entry map[string]any) bool {
		return entry["metric_name"] == "hostlink.agent_ws.connections.closed"
	})

	if activated["agent_id"] != "agent_ws_test" {
		t.Fatalf("activated entry = %#v", activated)
	}
	if opened["agent_id"] != "agent_ws_test" {
		t.Fatalf("opened metric = %#v", opened)
	}
	if connected["agent_id"] != "agent_ws_test" {
		t.Fatalf("connected metric = %#v", connected)
	}
	if disconnected["agent_id"] != "agent_ws_test" {
		t.Fatalf("disconnected entry = %#v", disconnected)
	}
	if closed["agent_id"] != "agent_ws_test" {
		t.Fatalf("closed metric = %#v", closed)
	}
}

func TestClientDeliveryDisabledHelloAckLeavesPollingEnabled(t *testing.T) {
	coordinator := rollout.NewCoordinator(true, 30*time.Second)
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithDeliveryEnabled(true), WithDeliveryCoordinator(coordinator))

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	hello := conn.waitForWrite(t)
	conn.readCh <- helloAckEnvelopeWithDirectives(hello.MessageID, wsprotocol.HelloAckPayload{DeliveryEnabled: false})
	waitFor(t, func() bool { return client.IsActive() }, "client to become active")
	if !coordinator.ShouldPoll() {
		t.Fatal("polling paused despite delivery-disabled hello ack")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientDialUsesSignedUpgradeHeaders(t *testing.T) {
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer)

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	conn.waitForWrite(t)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}

	for _, header := range []string{"X-Agent-ID", "X-Timestamp", "X-Nonce", "X-Signature", "X-Agent-Signature-Version"} {
		if dialer.headers.Get(header) == "" {
			t.Fatalf("expected signed upgrade header %s", header)
		}
	}
	if dialer.headers.Get("X-Agent-ID") != "agent_ws_test" {
		t.Fatalf("X-Agent-ID = %q", dialer.headers.Get("X-Agent-ID"))
	}
}

func TestClientHandlesAckWithoutTaskSideEffects(t *testing.T) {
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer)

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	conn.waitForWrite(t)
	conn.readCh <- wsprotocol.Envelope{
		ProtocolVersion: wsprotocol.ProtocolVersion,
		MessageID:       "msg_generic_ack",
		Type:            wsprotocol.TypeAck,
		AgentID:         "agent_ws_test",
		SentAt:          time.Now().UTC().Format(time.RFC3339),
		Payload: payloadMap(t, wsprotocol.BuildAck(wsprotocol.AckOptions{
			AckedMessageID: "msg_other",
			AckedType:      wsprotocol.TypeAck,
		})),
	}

	waitFor(t, func() bool { return client.LastAck() != nil }, "ack to be recorded")
	if client.LastAck().AckedMessageID != "msg_other" {
		t.Fatalf("last ack = %#v", client.LastAck())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}
func TestClientErrorMessageTriggersReconnect(t *testing.T) {
	first := newFakeConn()
	second := newFakeConn()
	dialer := &fakeDialer{conns: []*fakeConn{first, second}}
	sleeps := make(chan time.Duration, 2)
	client := newTestClient(t, dialer, WithSleepFunc(func(ctx context.Context, d time.Duration) error {
		sleeps <- d
		return nil
	}))

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	first.waitForWrite(t)
	first.readCh <- wsprotocol.Envelope{
		ProtocolVersion: wsprotocol.ProtocolVersion,
		MessageID:       "msg_error",
		Type:            wsprotocol.TypeError,
		AgentID:         "agent_ws_test",
		SentAt:          time.Now().UTC().Format(time.RFC3339),
		Payload: payloadMap(t, wsprotocol.BuildError(wsprotocol.ErrorOptions{
			Code:             "expected_agent_hello",
			Message:          "first message must be agent.hello",
			RelatedMessageID: "msg_hello",
		})),
	}

	select {
	case <-sleeps:
	case <-time.After(time.Second):
		t.Fatal("expected reconnect backoff sleep")
	}
	second.waitForWrite(t)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestNewFailsForMissingAgentState(t *testing.T) {
	state := agentstate.New(t.TempDir())

	_, err := New(Config{
		URL:            "ws://example.test/api/v1/agents/ws",
		AgentState:     state,
		PrivateKeyPath: saveTestPrivateKey(t, t.TempDir()),
	})

	if err == nil || !errors.Is(err, ErrAgentNotRegistered) {
		t.Fatalf("New error = %v, want ErrAgentNotRegistered", err)
	}
}

func TestNewFailsForMissingPrivateKey(t *testing.T) {
	state := agentstate.New(t.TempDir())
	if err := state.SetAgentID("agent_ws_test"); err != nil {
		t.Fatalf("set agent ID: %v", err)
	}

	_, err := New(Config{
		URL:            "ws://example.test/api/v1/agents/ws",
		AgentState:     state,
		PrivateKeyPath: filepath.Join(t.TempDir(), "missing.key"),
	})

	if err == nil {
		t.Fatal("expected missing private key error")
	}
}

func TestReconnectsAfterServerClose(t *testing.T) {
	first := newFakeConn()
	second := newFakeConn()
	dialer := &fakeDialer{conns: []*fakeConn{first, second}}
	sleeps := make(chan time.Duration, 2)
	client := newTestClient(t, dialer, WithSleepFunc(func(ctx context.Context, d time.Duration) error {
		sleeps <- d
		return nil
	}))

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	first.waitForWrite(t)
	first.readErr <- errors.New("server closed")
	select {
	case <-sleeps:
	case <-time.After(time.Second):
		t.Fatal("expected reconnect backoff sleep")
	}
	second.waitForWrite(t)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestReconnectsAfterPingFailure(t *testing.T) {
	first := newFakeConn()
	first.pingErr = errors.New("ping failed")
	second := newFakeConn()
	dialer := &fakeDialer{conns: []*fakeConn{first, second}}
	client := newTestClient(t, dialer,
		WithPingInterval(time.Millisecond),
		WithSleepFunc(func(ctx context.Context, d time.Duration) error { return nil }),
	)

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	first.waitForWrite(t)
	second.waitForWrite(t)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
	if !first.closed() {
		t.Fatal("expected first connection to be closed after ping failure")
	}
}

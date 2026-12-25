package wsclient

import (
	"context"
	"hostlink/app/services/localtaskstore"
	"path/filepath"
	"testing"
	"time"

	"hostlink/internal/wsprotocol"
)

func TestClientHelloAckAcknowledgedFinalsEmitOutboxAcknowledgementTelemetry(t *testing.T) {
	telemetryPath := filepath.Join(t.TempDir(), "hostlink-ws-telemetry.jsonl")
	t.Setenv("HOSTLINK_WS_TELEMETRY_PATH", telemetryPath)
	store := newClientTestStore(t)
	requireNoError(t, store.RecordFinal(localtaskstore.FinalResult{
		MessageID:          "msg-final-1",
		TaskID:             "task-1",
		ExecutionAttemptID: "attempt-1",
		Status:             "completed",
		ExitCode:           0,
		Payload:            `{"status":"completed","exit_code":0,"output_truncated":false,"error_truncated":false}`,
	}))
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithResultOutbox(store))

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	hello := conn.waitForWrite(t)
	conn.readCh <- helloAckEnvelopeWithDirectives(hello.MessageID, wsprotocol.HelloAckPayload{
		AcknowledgedFinalMessageIDs: []string{"msg-final-1"},
	})

	waitFor(t, func() bool {
		messages, err := store.UnackedMessages()
		return err == nil && len(messages) == 0
	}, "hello ack to remove final outbox message")

	var acknowledged map[string]any
	waitFor(t, func() bool {
		entries := telemetryEntries(t, telemetryPath)
		acknowledged = findTelemetryEntry(entries, func(entry map[string]any) bool {
			return entry["event"] == "hostlink.agent_ws.outbox.acknowledged" && entry["acked_message_id"] == "msg-final-1"
		})
		return len(acknowledged) > 0
	}, "telemetry for outbox acknowledgement")

	if acknowledged["acked_type"] != string(wsprotocol.TypeTaskFinal) || acknowledged["task_id"] != "task-1" {
		t.Fatalf("acknowledged event = %#v", acknowledged)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientAckRemovesResultMessageFromOutbox(t *testing.T) {
	telemetryPath := filepath.Join(t.TempDir(), "hostlink-ws-telemetry.jsonl")
	t.Setenv("HOSTLINK_WS_TELEMETRY_PATH", telemetryPath)
	store := newClientTestStore(t)
	requireNoError(t, store.AppendOutputChunk(localtaskstore.OutputChunk{
		MessageID:          "msg-output-1",
		TaskID:             "task-1",
		ExecutionAttemptID: "attempt-1",
		Stream:             "stdout",
		Sequence:           1,
		Payload:            "hello\n",
		ByteCount:          6,
	}))
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithResultOutbox(store))

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	conn.waitForWrite(t)
	conn.readCh <- ackEnvelope("msg_ack", "msg-output-1", wsprotocol.TypeTaskOutput)

	waitFor(t, func() bool {
		messages, err := store.UnackedMessages()
		return err == nil && len(messages) == 0
	}, "ack to remove outbox message")
	var ackMetric map[string]any
	var finalPendingAck map[string]any
	waitFor(t, func() bool {
		entries := telemetryEntries(t, telemetryPath)
		ackMetric = findTelemetryEntry(entries, func(entry map[string]any) bool {
			return entry["metric_name"] == "hostlink.local_store.outbox.pending_messages" && entry["value"] == float64(0)
		})
		finalPendingAck = findTelemetryEntry(entries, func(entry map[string]any) bool {
			return entry["event"] == "hostlink.agent_ws.outbox.acknowledged" && entry["acked_message_id"] == "msg-output-1"
		})
		return ackMetric["metric_name"] == "hostlink.local_store.outbox.pending_messages" &&
			finalPendingAck["task_id"] == "task-1" &&
			finalPendingAck["execution_attempt_id"] == "attempt-1"
	}, "telemetry for output outbox acknowledgement")
	if ackMetric["metric_name"] != "hostlink.local_store.outbox.pending_messages" {
		t.Fatalf("ack metric = %#v", ackMetric)
	}
	if finalPendingAck["task_id"] != "task-1" || finalPendingAck["execution_attempt_id"] != "attempt-1" {
		t.Fatalf("ack event = %#v", finalPendingAck)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientReplaysUnackedMessagesAfterHelloAck(t *testing.T) {
	telemetryPath := filepath.Join(t.TempDir(), "hostlink-ws-telemetry.jsonl")
	t.Setenv("HOSTLINK_WS_TELEMETRY_PATH", telemetryPath)
	store := newClientTestStore(t)
	requireNoError(t, store.AppendOutputChunk(localtaskstore.OutputChunk{
		MessageID:          "msg-output-1",
		TaskID:             "task-1",
		ExecutionAttemptID: "attempt-1",
		Stream:             "stdout",
		Sequence:           1,
		Payload:            "hello\n",
		ByteCount:          6,
	}))
	requireNoError(t, store.RecordFinal(localtaskstore.FinalResult{
		MessageID:          "msg-final-1",
		TaskID:             "task-1",
		ExecutionAttemptID: "attempt-1",
		Status:             "completed",
		ExitCode:           0,
		Payload:            `{"status":"completed","exit_code":0,"output_truncated":false,"error_truncated":false}`,
	}))
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithResultOutbox(store))

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	hello := conn.waitForWrite(t)
	conn.readCh <- wsprotocol.Envelope{
		ProtocolVersion: wsprotocol.ProtocolVersion,
		MessageID:       "msg_hello_ack",
		Type:            wsprotocol.TypeAgentHelloAck,
		AgentID:         "agent_ws_test",
		SentAt:          time.Now().UTC().Format(time.RFC3339),
		Payload: payloadMap(t, wsprotocol.BuildAck(wsprotocol.AckOptions{
			AckedMessageID: hello.MessageID,
			AckedType:      wsprotocol.TypeAgentHello,
		})),
	}

	output := conn.waitForWrite(t)
	final := conn.waitForWrite(t)
	if output.MessageID != "msg-output-1" || output.Type != wsprotocol.TypeTaskOutput {
		t.Fatalf("first replay = %#v", output)
	}
	if final.MessageID != "msg-final-1" || final.Type != wsprotocol.TypeTaskFinal {
		t.Fatalf("second replay = %#v", final)
	}
	entries := telemetryEntries(t, telemetryPath)
	outputResend := findTelemetryEntry(entries, func(entry map[string]any) bool {
		return entry["metric_name"] == "hostlink.agent_ws.outbox.resends" && entry["message_id"] == "msg-output-1"
	})
	finalResend := findTelemetryEntry(entries, func(entry map[string]any) bool {
		return entry["metric_name"] == "hostlink.agent_ws.outbox.resends" && entry["message_id"] == "msg-final-1"
	})
	if outputResend["message_type"] != string(wsprotocol.TypeTaskOutput) {
		t.Fatalf("output resend = %#v", outputResend)
	}
	if finalResend["message_type"] != string(wsprotocol.TypeTaskFinal) {
		t.Fatalf("final resend = %#v", finalResend)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientRetryableErrorKeepsConnectionAndOutboxMessage(t *testing.T) {
	store := newClientTestStore(t)
	requireNoError(t, store.AppendOutputChunk(localtaskstore.OutputChunk{
		MessageID:          "msg-output-1",
		TaskID:             "task-1",
		ExecutionAttemptID: "attempt-1",
		Stream:             "stdout",
		Sequence:           1,
		Payload:            "hello\n",
		ByteCount:          6,
	}))
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithResultOutbox(store))

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	conn.waitForWrite(t)
	conn.readCh <- wsprotocol.Envelope{
		ProtocolVersion: wsprotocol.ProtocolVersion,
		MessageID:       "msg_error",
		Type:            wsprotocol.TypeError,
		AgentID:         "agent_ws_test",
		SentAt:          time.Now().UTC().Format(time.RFC3339),
		Payload: payloadMap(t, wsprotocol.BuildError(wsprotocol.ErrorOptions{
			Code:                    "output_sequence_gap",
			Message:                 "expected sequence 2",
			Retryable:               true,
			RelatedMessageID:        "msg-output-1",
			HighestAcceptedSequence: intValuePtr(1),
		})),
	}

	waitFor(t, func() bool { return !conn.closed() }, "connection to remain open")
	messages, err := store.UnackedMessages()
	if err != nil {
		t.Fatalf("unacked messages: %v", err)
	}
	if len(messages) != 1 || messages[0].MessageID != "msg-output-1" {
		t.Fatalf("messages = %#v", messages)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientRetryableOutputGapReplaysFromHighestAcceptedSequence(t *testing.T) {
	store := newClientTestStore(t)
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithResultOutbox(store))

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	hello := conn.waitForWrite(t)
	conn.readCh <- helloAckEnvelopeWithDirectives(hello.MessageID, wsprotocol.HelloAckPayload{OutputReplay: []wsprotocol.OutputReplayDirective{}})
	waitFor(t, func() bool { return client.IsActive() }, "client to become active")
	requireNoError(t, client.SendOutput(context.Background(), localtaskstore.OutputChunk{
		MessageID: "msg-output-1", TaskID: "task-1", ExecutionAttemptID: "attempt-1", Stream: "stdout", Sequence: 1, Payload: "hello", ByteCount: 5,
	}))
	requireNoError(t, client.SendOutput(context.Background(), localtaskstore.OutputChunk{
		MessageID: "msg-output-2", TaskID: "task-1", ExecutionAttemptID: "attempt-1", Stream: "stdout", Sequence: 2, Payload: "world", ByteCount: 5,
	}))
	_ = conn.waitForWrite(t)
	_ = conn.waitForWrite(t)

	zero := 0
	conn.readCh <- wsprotocol.Envelope{
		ProtocolVersion: wsprotocol.ProtocolVersion,
		MessageID:       "msg_error",
		Type:            wsprotocol.TypeError,
		AgentID:         "agent_ws_test",
		SentAt:          time.Now().UTC().Format(time.RFC3339),
		Payload: payloadMap(t, wsprotocol.BuildError(wsprotocol.ErrorOptions{
			Code:                    "output_sequence_gap",
			Message:                 "expected sequence 1",
			Retryable:               true,
			RelatedMessageID:        "msg-output-2",
			HighestAcceptedSequence: &zero,
		})),
	}

	replayedFirst := conn.waitForWrite(t)
	replayedSecond := conn.waitForWrite(t)
	if replayedFirst.MessageID != "msg-output-1" || replayedSecond.MessageID != "msg-output-2" {
		t.Fatalf("replayed messages = %#v then %#v", replayedFirst, replayedSecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientDuplicateOutputChaosSendsChunkTwice(t *testing.T) {
	t.Setenv("HOSTLINK_WS_CHAOS_DUPLICATE_OUTPUT", "true")
	store := newClientTestStore(t)
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithResultOutbox(store))

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	hello := conn.waitForWrite(t)
	conn.readCh <- helloAckEnvelopeWithDirectives(hello.MessageID, wsprotocol.HelloAckPayload{OutputReplay: []wsprotocol.OutputReplayDirective{}})
	waitFor(t, func() bool { return client.IsActive() }, "client to become active")
	requireNoError(t, client.SendOutput(context.Background(), localtaskstore.OutputChunk{
		MessageID: "msg-output-1", TaskID: "task-1", ExecutionAttemptID: "attempt-1", Stream: "stdout", Sequence: 1, Payload: "hello", ByteCount: 5,
	}))

	first := conn.waitForWrite(t)
	duplicate := conn.waitForWrite(t)
	if first.MessageID != "msg-output-1" || duplicate.MessageID != "msg-output-1" {
		t.Fatalf("duplicate output writes = %#v then %#v", first, duplicate)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestClientDropOutputSequenceChaosStoresButDoesNotSendOnce(t *testing.T) {
	t.Setenv("HOSTLINK_WS_CHAOS_DROP_OUTPUT_SEQUENCE", "1")
	store := newClientTestStore(t)
	conn := newFakeConn()
	dialer := &fakeDialer{conn: conn}
	client := newTestClient(t, dialer, WithResultOutbox(store))

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Start(runCtx) }()

	hello := conn.waitForWrite(t)
	conn.readCh <- helloAckEnvelopeWithDirectives(hello.MessageID, wsprotocol.HelloAckPayload{OutputReplay: []wsprotocol.OutputReplayDirective{}})
	waitFor(t, func() bool { return client.IsActive() }, "client to become active")
	requireNoError(t, client.SendOutput(context.Background(), localtaskstore.OutputChunk{
		MessageID: "msg-output-1", TaskID: "task-1", ExecutionAttemptID: "attempt-1", Stream: "stdout", Sequence: 1, Payload: "hello", ByteCount: 5,
	}))

	select {
	case written := <-conn.writeCh:
		t.Fatalf("unexpected output write = %#v", written)
	case <-time.After(20 * time.Millisecond):
	}
	messages, err := store.UnackedMessages()
	requireNoError(t, err)
	if len(messages) != 1 || messages[0].MessageID != "msg-output-1" {
		t.Fatalf("stored messages = %#v", messages)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

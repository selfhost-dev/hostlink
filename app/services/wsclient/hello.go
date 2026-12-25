package wsclient

import (
	"fmt"
	"time"

	"hostlink/app/services/localtaskstore"
	"hostlink/domain/task"
	"hostlink/internal/telemetry"
	"hostlink/internal/wsprotocol"
	"hostlink/version"
)

// RunningTaskLister is the task runner: it lists every attempt it holds, queued or running,
// poll-loop runs included.
type RunningTaskLister interface {
	RunningTasks() []task.RunningAttempt
}

func (c *Client) buildHello() wsprotocol.Envelope {
	payload := c.buildHelloPayload()
	return wsprotocol.Envelope{
		ProtocolVersion: wsprotocol.ProtocolVersion,
		MessageID:       fmt.Sprintf("msg_%d", time.Now().UnixNano()),
		Type:            wsprotocol.TypeAgentHello,
		AgentID:         c.agentID,
		SentAt:          time.Now().UTC().Format(time.RFC3339),
		Payload:         payloadFromValue(payload),
	}
}

// buildHelloPayload builds the reconnect snapshot. It sets complete_task_snapshot only when the
// local store was read and running_tasks names every attempt the task runner holds: with it,
// the server releases every in_progress task of this agent the hello names nowhere
// (selfhost #7625, #7740). The runner is asked before and after the store is read, and every
// (task, attempt) pair of both answers is named. A run that ended before the first ask recorded
// its final before the runner let it go (a panicked run too: its interrupted final is queued
// before its reservation is released), so the store read names it. A run the runner took up
// after the first ask came from a heartbeat or a poll (the session is closed), which hand out
// pending tasks, and the release touches in_progress tasks only.
func (c *Client) buildHelloPayload() wsprotocol.HelloPayload {
	payload := wsprotocol.HelloPayload{
		ReceivedNotStarted: []wsprotocol.ReceivedNotStartedAttempt{},
		UnackedFinals:      []wsprotocol.UnackedFinalSnapshot{},
		UnackedOutput:      []wsprotocol.UnackedOutputRange{},
		SpoolStatus:        wsprotocol.SpoolStatus{},
		ClientVersion:      version.Version,
		Capabilities: wsprotocol.HelloCapabilities{
			ResultsEnabled:  c.resultsEnabled,
			DeliveryEnabled: c.deliveryEnabled,
			SealedEnv:       true,
		},
	}

	var before []task.RunningAttempt
	if c.running != nil {
		before = c.running.RunningTasks()
	}

	incomplete := ""
	if c.receipts == nil {
		incomplete = "store_unavailable"
	} else if snapshot, err := c.receipts.Snapshot(); err != nil {
		incomplete = "store_read_failed"
	} else {
		fillHelloFromSnapshot(&payload, snapshot)
	}

	if c.running == nil {
		if incomplete == "" {
			incomplete = "no_task_runner"
		}
	} else {
		after, afterComplete := task.ReportableAttempts(c.running.RunningTasks())
		earlier, beforeComplete := task.ReportableAttempts(before)
		attempts := task.UnionAttempts(earlier, after)
		payload.RunningTasks = make([]wsprotocol.RunningTaskAttempt, 0, len(attempts))
		for _, attempt := range attempts {
			payload.RunningTasks = append(payload.RunningTasks, wsprotocol.RunningTaskAttempt{
				TaskID:             attempt.TaskID,
				ExecutionAttemptID: attempt.ExecutionAttemptID,
			})
		}
		switch {
		case incomplete != "":
		case !afterComplete || !beforeComplete:
			incomplete = "attempt_without_id"
		case heartbeatReportSize(attempts, payload.UnackedFinals) > task.MaxReportedAttempts:
			// Heartbeats send no report over the cap, so a task the server released
			// would never be taken back.
			incomplete = "over_report_cap"
		}
	}

	if incomplete == "" && c.snapshotGate != nil {
		// Config.TaskSnapshotGate: startup recovery could not list the runs a previous agent
		// process left behind, or one it killed is still alive (selfhost #7778).
		incomplete = c.snapshotGate()
	}

	payload.Capabilities.CompleteTaskSnapshot = incomplete == ""
	if incomplete != "" {
		telemetry.Event("hostlink.agent_ws.hello.incomplete_task_snapshot", map[string]any{
			"agent_id": c.agentID,
			"reason":   incomplete,
		})
	}
	return payload
}

// heartbeatReportSize is how many attempts a heartbeat would report: one per task named by the
// runner or by an unacknowledged final, as the heartbeat merges them.
func heartbeatReportSize(running []task.RunningAttempt, finals []wsprotocol.UnackedFinalSnapshot) int {
	finalAttempts := make([]task.RunningAttempt, 0, len(finals))
	for _, final := range finals {
		finalAttempts = append(finalAttempts, task.RunningAttempt{TaskID: final.TaskID, ExecutionAttemptID: final.ExecutionAttemptID})
	}
	return len(task.MergeAttempts(running, finalAttempts))
}

func fillHelloFromSnapshot(payload *wsprotocol.HelloPayload, snapshot localtaskstore.Snapshot) {
	if snapshot.RunningTask != nil {
		payload.RunningTask = &wsprotocol.RunningTaskSnapshot{
			TaskID:             snapshot.RunningTask.TaskID,
			ExecutionAttemptID: snapshot.RunningTask.ExecutionAttemptID,
			StartedAt:          formatTime(snapshot.RunningTask.StartedAt),
			LastOutputSequence: map[string]int{
				"stdout": int(snapshot.RunningTask.LastOutputSequence["stdout"]),
				"stderr": int(snapshot.RunningTask.LastOutputSequence["stderr"]),
			},
		}
	}
	for _, attempt := range snapshot.ReceivedNotStarted {
		payload.ReceivedNotStarted = append(payload.ReceivedNotStarted, wsprotocol.ReceivedNotStartedAttempt{
			TaskID:             attempt.TaskID,
			ExecutionAttemptID: attempt.ExecutionAttemptID,
			ReceivedAt:         formatTime(attempt.ReceivedAt),
		})
	}
	for _, final := range snapshot.UnackedFinals {
		payload.UnackedFinals = append(payload.UnackedFinals, wsprotocol.UnackedFinalSnapshot{
			MessageID:          final.MessageID,
			TaskID:             final.TaskID,
			ExecutionAttemptID: final.ExecutionAttemptID,
			Status:             wsprotocol.FinalStatus(final.Status),
			ExitCode:           final.ExitCode,
			Output:             final.Output,
			Error:              final.Error,
			InterruptReason:    final.InterruptReason,
			OutputTruncated:    final.OutputTruncated,
			ErrorTruncated:     final.ErrorTruncated,
		})
	}
	for _, outputRange := range snapshot.UnackedOutput {
		payload.UnackedOutput = append(payload.UnackedOutput, wsprotocol.UnackedOutputRange{
			TaskID:             outputRange.TaskID,
			ExecutionAttemptID: outputRange.ExecutionAttemptID,
			Stream:             wsprotocol.Stream(outputRange.Stream),
			FirstSequence:      int(outputRange.FirstSequence),
			LastSequence:       int(outputRange.LastSequence),
			TruncatedLocally:   outputRange.TruncatedLocally,
		})
	}
	payload.SpoolStatus = wsprotocol.SpoolStatus{
		BytesUsed:        snapshot.SpoolStatus.BytesUsed,
		ByteCap:          snapshot.SpoolStatus.ByteCap,
		HasRotatedChunks: snapshot.SpoolStatus.HasRotatedChunks,
	}
}

func (c *Client) applyHelloAckLocalState(ack wsprotocol.HelloAckPayload) error {
	if c.outbox != nil {
		for _, messageID := range ack.AcknowledgedFinalMessageIDs {
			message, found, err := c.outbox.UnackedMessage(messageID)
			if err != nil {
				return err
			}
			if err := c.outbox.AckMessage(messageID); err != nil {
				return err
			}
			if found {
				telemetry.Event("hostlink.agent_ws.outbox.acknowledged", map[string]any{
					"agent_id":             c.agentID,
					"task_id":              message.TaskID,
					"execution_attempt_id": message.ExecutionAttemptID,
					"acked_message_id":     messageID,
					"acked_type":           string(protocolMessageTypeForOutboxMessage(message)),
				})
			}
		}
	}
	if c.receipts != nil {
		for _, attempt := range ack.DiscardedAttempts {
			if err := c.receipts.DiscardReceived(attempt.TaskID, attempt.ExecutionAttemptID); err != nil {
				return err
			}
		}
	}
	return nil
}

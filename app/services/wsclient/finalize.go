package wsclient

import (
	"context"

	"hostlink/app/services/localtaskstore"
	"hostlink/internal/telemetry"
)

// FinalizeAbandonedRun ends the local record of an attempt whose run ended without a result the
// agent could read (the task runner recovered a panic, or an adopted run of a previous agent
// process ended): a received or running record becomes interrupted, with an interrupted final
// carrying reason in the outbox. Without it the record stays "running" and every later hello
// names it, so the server keeps its lease (selfhost #7740). With the result channel on, the
// final is sent now when the session is active, else with the next hello's unacked_finals and
// replay; with it off, the outcome tells the caller to report over HTTP (selfhost #7778).
func (c *Client) FinalizeAbandonedRun(ctx context.Context, taskID, executionAttemptID, reason string) (localtaskstore.FinalOutcome, error) {
	if c.recovery == nil {
		return localtaskstore.FinalNotQueued, nil
	}
	message, queued, err := c.recovery.MarkAttemptInterrupted(taskID, executionAttemptID, reason)
	if err != nil || !queued {
		return localtaskstore.FinalNotQueued, err
	}
	telemetry.Event("hostlink.agent_ws.task.abandoned_run_finalized", map[string]any{
		"agent_id":             c.agentID,
		"task_id":              taskID,
		"execution_attempt_id": executionAttemptID,
		"message_id":           message.MessageID,
	})
	if !c.resultsEnabled {
		return localtaskstore.FinalQueuedLocally, nil
	}
	return localtaskstore.FinalQueuedForWebSocket, c.sendIfActive(ctx, envelopeFromOutboxMessage(c.agentID, message))
}

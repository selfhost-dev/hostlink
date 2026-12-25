package wsclient

import (
	"context"

	"hostlink/app/services/localtaskstore"
	"hostlink/internal/telemetry"
)

// FinalizeAbandonedRun ends the local record of an attempt whose run ended without a result the
// agent could read (the task runner recovered a panic, or an adopted run of a previous agent
// process ended): a received or running record becomes interrupted, with an interrupted final
// carrying why (its error and interrupt_reason) in the outbox. Without it the record stays "running" and every later hello
// names it, so the server keeps its lease (selfhost #7740). With the result channel on, the
// final is sent now when the session is active, else with the next hello's unacked_finals and
// replay; with it off, the outcome tells the caller to report over HTTP (selfhost #7778).
func (c *Client) FinalizeAbandonedRun(ctx context.Context, taskID, executionAttemptID string, why localtaskstore.Interruption) (localtaskstore.FinalOutcome, error) {
	if c.recovery == nil {
		return localtaskstore.FinalNoRecord, nil
	}
	message, queued, err := c.recovery.MarkAttemptInterrupted(taskID, executionAttemptID, why)
	if err != nil {
		return localtaskstore.FinalNotQueued, err
	}
	if !queued {
		return c.unqueuedOutcome(taskID, executionAttemptID), nil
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

// unqueuedOutcome tells an attempt whose record had ended from one that never had a record
// (local delivery off records nothing); only the latter still needs its result reported.
func (c *Client) unqueuedOutcome(taskID, executionAttemptID string) localtaskstore.FinalOutcome {
	if c.receipts == nil {
		return localtaskstore.FinalNoRecord
	}
	state, err := c.receipts.TaskState(taskID, executionAttemptID)
	if err == nil && !state.Exists {
		return localtaskstore.FinalNoRecord
	}
	return localtaskstore.FinalNotQueued
}

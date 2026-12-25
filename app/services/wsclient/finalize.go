package wsclient

import (
	"context"

	"hostlink/internal/telemetry"
)

// FinalizeAbandonedRun ends the local record of an attempt whose run stopped without a result
// (the task runner recovered a panic): a received or running record becomes interrupted, with
// an interrupted final in the outbox. Without it the record stays "running" and every later
// hello names it, so the server keeps its lease (selfhost #7740). The final is sent now when
// the result channel is on and the session active; otherwise it rides the next hello's
// unacked_finals and replay, as a final queued at startup does.
func (c *Client) FinalizeAbandonedRun(ctx context.Context, taskID, executionAttemptID string) error {
	if c.recovery == nil {
		return nil
	}
	message, queued, err := c.recovery.MarkAttemptInterrupted(taskID, executionAttemptID)
	if err != nil || !queued {
		return err
	}
	telemetry.Event("hostlink.agent_ws.task.abandoned_run_finalized", map[string]any{
		"agent_id":             c.agentID,
		"task_id":              taskID,
		"execution_attempt_id": executionAttemptID,
		"message_id":           message.MessageID,
	})
	if !c.resultsEnabled {
		return nil
	}
	return c.sendIfActive(ctx, envelopeFromOutboxMessage(c.agentID, message))
}

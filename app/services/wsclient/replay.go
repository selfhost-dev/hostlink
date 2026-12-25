package wsclient

import (
	"context"

	"hostlink/app/services/localtaskstore"
	"hostlink/internal/telemetry"
	"hostlink/internal/wsprotocol"
)

func (c *Client) handleRetryableError(ctx context.Context, conn Conn, payload wsprotocol.ErrorPayload) error {
	if c.outbox == nil || payload.Code != "output_sequence_gap" || payload.RelatedMessageID == "" || payload.HighestAcceptedSequence == nil {
		return nil
	}
	message, found, err := c.outbox.UnackedMessage(payload.RelatedMessageID)
	if err != nil || !found {
		return err
	}
	nextSequence := int64(*payload.HighestAcceptedSequence + 1)
	messages, err := c.outbox.UnackedMessagesFrom(message.TaskID, message.ExecutionAttemptID, message.Stream, nextSequence)
	if err != nil {
		return err
	}
	for _, replay := range messages {
		if err := c.resendOutboxMessage(ctx, conn, replay, "retryable_output_gap"); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) replayRequestedOutput(ctx context.Context, conn Conn, replayRequests []wsprotocol.OutputReplayDirective) error {
	if c.outbox == nil {
		return nil
	}
	for _, replay := range replayRequests {
		messages, err := c.outbox.UnackedMessagesFrom(replay.TaskID, replay.ExecutionAttemptID, string(replay.Stream), int64(replay.NextSequence))
		if err != nil {
			return err
		}
		for _, message := range messages {
			if err := c.resendOutboxMessage(ctx, conn, message, "output_replay"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Client) replayUnacked(ctx context.Context, conn Conn) error {
	if c.outbox == nil {
		return nil
	}
	messages, err := c.outbox.UnackedMessages()
	if err != nil {
		return err
	}
	for _, message := range messages {
		if err := c.resendOutboxMessage(ctx, conn, message, "hello_replay"); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) resendOutboxMessage(ctx context.Context, conn Conn, message localtaskstore.OutboxMessage, reason string) error {
	telemetry.Metric("hostlink.agent_ws.outbox.resends", 1, map[string]any{
		"agent_id":             c.agentID,
		"task_id":              message.TaskID,
		"execution_attempt_id": message.ExecutionAttemptID,
		"message_id":           message.MessageID,
		"message_type":         string(protocolMessageTypeForOutboxMessage(message)),
		"reason":               reason,
	})
	return c.writeEnvelope(ctx, conn, envelopeFromOutboxMessage(c.agentID, message))
}

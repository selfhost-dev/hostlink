package wsclient

import (
	"fmt"

	"hostlink/app/services/localtaskstore"
)

type attemptKey struct {
	taskID             string
	executionAttemptID string
}

// claimEnqueue reports whether a delivery may queue the attempt: its local record says received
// (never started) and this agent process has not queued it yet. A record a previous agent
// process left received is queued on its first redelivery (selfhost #7814); a duplicate delivery
// while the attempt waits in the queue is not queued again. The record is read under the lock
// recordStarted holds, so a delivery racing the run's start sees either the claim or the running
// record.
func (c *Client) claimEnqueue(taskID, executionAttemptID string) (bool, error) {
	c.enqueueMu.Lock()
	defer c.enqueueMu.Unlock()
	key := attemptKey{taskID: taskID, executionAttemptID: executionAttemptID}
	if _, queued := c.enqueued[key]; queued {
		return false, nil
	}
	state, err := c.receipts.TaskState(taskID, executionAttemptID)
	if err != nil {
		return false, err
	}
	if !state.Exists || state.Status != localtaskstore.TaskStatusReceived {
		return false, nil
	}
	if c.enqueued == nil {
		c.enqueued = make(map[attemptKey]struct{})
	}
	c.enqueued[key] = struct{}{}
	return true, nil
}

// ReleaseQueuedRun drops the claim of an attempt whose run ended. The task runner records the
// start before it launches the script, so a claim still held then is an attempt that never
// launched. A later redelivery queues it again only if its record still says received; a panic
// ends the record as interrupted, so a redelivery replays that final instead. After the start,
// the running record keeps a redelivery from queueing it.
func (c *Client) ReleaseQueuedRun(taskID, executionAttemptID string) {
	c.releaseEnqueue(taskID, executionAttemptID)
}

// releaseEnqueue drops a claim whose attempt was not queued (the enqueue failed, or the runner
// already held the task ID), so a later redelivery queues it.
func (c *Client) releaseEnqueue(taskID, executionAttemptID string) {
	c.enqueueMu.Lock()
	defer c.enqueueMu.Unlock()
	delete(c.enqueued, attemptKey{taskID: taskID, executionAttemptID: executionAttemptID})
}

// recordStarted records the attempt as running and drops its claim: from then on the running
// record keeps a redelivery from queueing it again. A claimed attempt (queued from a delivery) is
// started only while its record says received: one the server discarded on reconnect while it
// waited in the queue is refused with ErrStaleAttempt and its claim dropped, so the stale run
// never launches (selfhost #7814). An attempt with no claim (the poll loop's or a heartbeat's
// task, which has no record, or SendStarted after the launch) is recorded as before.
func (c *Client) recordStarted(taskID, executionAttemptID string) error {
	c.enqueueMu.Lock()
	defer c.enqueueMu.Unlock()
	key := attemptKey{taskID: taskID, executionAttemptID: executionAttemptID}
	if _, claimed := c.enqueued[key]; claimed {
		started, err := c.receipts.StartReceived(taskID, executionAttemptID)
		if err != nil {
			return err
		}
		delete(c.enqueued, key)
		if !started {
			return fmt.Errorf("task %s (execution_attempt_id=%s): %w", taskID, executionAttemptID, localtaskstore.ErrStaleAttempt)
		}
		return nil
	}
	return c.receipts.RecordStarted(taskID, executionAttemptID)
}

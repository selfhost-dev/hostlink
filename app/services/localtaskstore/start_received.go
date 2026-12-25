package localtaskstore

import (
	"errors"
	"fmt"
)

// ErrStaleAttempt is why a delivered attempt waiting in the task runner's queue is not started:
// its record no longer says received. The server discarded it on reconnect (it moved on to a new
// attempt, the task ended, or another agent holds the lease), or it has already started or
// ended. The WebSocket client returns it, wrapped, when StartReceived refuses a queued attempt;
// it lives here so the task runner can check it without importing the client. Nothing is
// reported for it (selfhost #7814).
var ErrStaleAttempt = errors.New("the attempt's record no longer says received")

// StartReceived records a received attempt as started (running) and reports whether it did. A
// missing record (discarded) or one past received is left alone and false is returned. The check
// and the write are one statement, so a discard racing the start either removes the received
// record first, and the start is refused, or finds it running and leaves it.
func (s *Store) StartReceived(taskID, executionAttemptID string) (bool, error) {
	if taskID == "" {
		return false, fmt.Errorf("task ID is required")
	}
	if executionAttemptID == "" {
		return false, fmt.Errorf("execution attempt ID is required")
	}
	result := s.db.Model(&taskExecutionRecord{}).
		Where("task_id = ? AND execution_attempt_id = ? AND status = ?", taskID, executionAttemptID, TaskStatusReceived).
		Update("status", TaskStatusRunning)
	if result.Error != nil {
		return false, fmt.Errorf("record task start: %w", result.Error)
	}
	return result.RowsAffected == 1, nil
}

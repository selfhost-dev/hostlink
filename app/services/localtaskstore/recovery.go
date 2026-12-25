package localtaskstore

import (
	"encoding/json"
	"strings"

	"gorm.io/gorm"
)

// AbandonedRunError is the error an interrupted final carries when the task runner recovered
// from a panic during the run (selfhost #7740).
const AbandonedRunError = "hostlink's task runner stopped this run after an internal error (panic)"

type RecoveryStore interface {
	Snapshot() (Snapshot, error)
	MarkInterruptedRunningTasks() error
	MarkAttemptInterrupted(taskID, executionAttemptID string) (OutboxMessage, bool, error)
}

type interruptedFinalPayload struct {
	Status          string `json:"status"`
	ExitCode        int    `json:"exit_code"`
	Error           string `json:"error,omitempty"`
	OutputTruncated bool   `json:"output_truncated"`
	ErrorTruncated  bool   `json:"error_truncated"`
}

// MarkInterruptedRunningTasks ends every record a previous process left running: each becomes
// interrupted with an interrupted final queued in the outbox.
func (s *Store) MarkInterruptedRunningTasks() error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var running []taskExecutionRecord
		if err := tx.Where("status = ?", TaskStatusRunning).Find(&running).Error; err != nil {
			return err
		}

		for _, record := range running {
			if _, _, err := interruptRecord(tx, record, ""); err != nil {
				return err
			}
		}
		return nil
	})
}

// MarkAttemptInterrupted ends the record of one attempt whose run stopped without a result in
// this process (the task runner recovered a panic). A received or running record becomes
// interrupted with an interrupted final queued in the outbox, which it returns with true; a
// missing or already ended record is left alone and false is returned.
func (s *Store) MarkAttemptInterrupted(taskID, executionAttemptID string) (OutboxMessage, bool, error) {
	var message OutboxMessage
	var queued bool
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var records []taskExecutionRecord
		err := tx.Where("task_id = ? AND execution_attempt_id = ? AND status IN ?", taskID, executionAttemptID,
			[]string{TaskStatusReceived, TaskStatusRunning}).Limit(1).Find(&records).Error
		if err != nil || len(records) == 0 {
			return err
		}
		outbox, created, err := interruptRecord(tx, records[0], AbandonedRunError)
		if err != nil {
			return err
		}
		message = outboxMessageFromRecord(outbox)
		queued = created
		return nil
	})
	if err != nil {
		return OutboxMessage{}, false, err
	}
	if queued {
		s.emitOutboxMetrics(taskID, executionAttemptID)
	}
	return message, queued, nil
}

// interruptRecord marks a record interrupted and queues its interrupted final unless one is
// already queued. It returns the final and whether it queued it now.
func interruptRecord(tx *gorm.DB, record taskExecutionRecord, errMsg string) (outboxMessageRecord, bool, error) {
	if err := tx.Model(&record).Updates(map[string]any{
		"status":    TaskStatusInterrupted,
		"exit_code": -1,
	}).Error; err != nil {
		return outboxMessageRecord{}, false, err
	}

	messageID := interruptedMessageID(record.TaskID, record.ExecutionAttemptID)
	var existing []outboxMessageRecord
	if err := tx.Where("message_id = ?", messageID).Limit(1).Find(&existing).Error; err != nil {
		return outboxMessageRecord{}, false, err
	}
	if len(existing) > 0 {
		return existing[0], false, nil
	}

	payload, err := json.Marshal(interruptedFinalPayload{
		Status:          TaskStatusInterrupted,
		ExitCode:        -1,
		Error:           errMsg,
		OutputTruncated: record.OutputTruncated,
		ErrorTruncated:  record.ErrorTruncated,
	})
	if err != nil {
		return outboxMessageRecord{}, false, err
	}
	outbox := outboxMessageRecord{
		MessageID:          messageID,
		TaskID:             record.TaskID,
		ExecutionAttemptID: record.ExecutionAttemptID,
		Type:               OutboxMessageTypeFinal,
		Payload:            string(payload),
		ByteCount:          int64(len(payload)),
	}
	if err := tx.Create(&outbox).Error; err != nil {
		return outboxMessageRecord{}, false, err
	}
	return outbox, true, nil
}

func interruptedMessageID(taskID, executionAttemptID string) string {
	return "local-interrupted-" + strings.NewReplacer("/", "-", " ", "-", "|", "-").Replace(taskID+"-"+executionAttemptID)
}

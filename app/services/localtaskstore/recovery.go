package localtaskstore

import (
	"encoding/json"
	"strings"

	"hostlink/domain/task"

	"gorm.io/gorm"
)

// AbandonedRunError is the error an interrupted final carries when the task runner recovered
// from a panic during the run (selfhost #7740).
const AbandonedRunError = "hostlink's task runner stopped this run after an internal error (panic)"

// AdoptedRunError is the error an interrupted final carries for a run a previous agent process
// left running: the agent waited for it to end, but cannot know its output or exit code
// (selfhost #7778).
const AdoptedRunError = "hostlink restarted while this run was in progress; it waited for the run to end, but the run's output and exit code were lost"

// Interruption is why the agent itself ends an attempt as interrupted: the error text (for
// older servers and people) and a structured code, sent as interrupt_reason on the WebSocket
// final and the HTTP report (selfhost #7760).
type Interruption struct {
	Error string
	Code  string
}

var (
	// AgentPanic: the task runner recovered a panic during the run.
	AgentPanic = Interruption{Error: AbandonedRunError, Code: "agent_panic"}
	// AdoptedRunOutputLost: an adopted run of a previous agent process ended; its output and
	// exit code went with that process.
	AdoptedRunOutputLost = Interruption{Error: AdoptedRunError, Code: "adopted_run_output_lost"}
)

// FinalOutcome is what finalizing an attempt locally led to.
type FinalOutcome int

const (
	// FinalNotQueued: the attempt's record had already ended, so nothing was queued.
	FinalNotQueued FinalOutcome = iota
	// FinalQueuedForWebSocket: an interrupted final was queued and the WebSocket result channel
	// delivers it (now, or replayed on reconnect).
	FinalQueuedForWebSocket
	// FinalQueuedLocally: an interrupted final was queued, but the WebSocket result channel is
	// off, so the caller reports the result over HTTP.
	FinalQueuedLocally
	// FinalNoRecord: the attempt never had a record (local delivery off, or no store), so the
	// caller reports the result over HTTP.
	FinalNoRecord
)

type RecoveryStore interface {
	Snapshot() (Snapshot, error)
	MarkInterruptedRunningTasks() error
	MarkAttemptInterrupted(taskID, executionAttemptID string, why Interruption) (OutboxMessage, bool, error)
}

type interruptedFinalPayload struct {
	Status          string `json:"status"`
	ExitCode        int    `json:"exit_code"`
	Error           string `json:"error,omitempty"`
	InterruptReason string `json:"interrupt_reason,omitempty"`
	OutputTruncated bool   `json:"output_truncated"`
	ErrorTruncated  bool   `json:"error_truncated"`
}

// MarkInterruptedRunningTasks ends every record a previous process left running: each becomes
// interrupted with an interrupted final queued in the outbox.
func (s *Store) MarkInterruptedRunningTasks() error {
	return s.MarkInterruptedRunningTasksExcept(nil)
}

// MarkInterruptedRunningTasksExcept is MarkInterruptedRunningTasks leaving alone the attempts in
// keep: runs whose process is still alive, which the agent adopts (selfhost #7778).
func (s *Store) MarkInterruptedRunningTasksExcept(keep []task.RunningAttempt) error {
	kept := make(map[task.RunningAttempt]struct{}, len(keep))
	for _, attempt := range keep {
		kept[attempt] = struct{}{}
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		var running []taskExecutionRecord
		if err := tx.Where("status = ?", TaskStatusRunning).Find(&running).Error; err != nil {
			return err
		}

		for _, record := range running {
			if _, ok := kept[task.RunningAttempt{TaskID: record.TaskID, ExecutionAttemptID: record.ExecutionAttemptID}]; ok {
				continue
			}
			if _, _, err := interruptRecord(tx, record, Interruption{}); err != nil {
				return err
			}
		}
		return nil
	})
}

// MarkAttemptInterrupted ends the record of one attempt whose run ended without a result the
// agent could read (the task runner recovered a panic, or an adopted run of a previous agent
// process ended). A received or running record becomes interrupted with an interrupted final
// carrying why queued in the outbox, which it returns with true; a missing or already ended
// record is left alone and false is returned.
func (s *Store) MarkAttemptInterrupted(taskID, executionAttemptID string, why Interruption) (OutboxMessage, bool, error) {
	var message OutboxMessage
	var queued bool
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var records []taskExecutionRecord
		err := tx.Where("task_id = ? AND execution_attempt_id = ? AND status IN ?", taskID, executionAttemptID,
			[]string{TaskStatusReceived, TaskStatusRunning}).Limit(1).Find(&records).Error
		if err != nil || len(records) == 0 {
			return err
		}
		outbox, created, err := interruptRecord(tx, records[0], why)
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
func interruptRecord(tx *gorm.DB, record taskExecutionRecord, why Interruption) (outboxMessageRecord, bool, error) {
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
		Error:           why.Error,
		InterruptReason: why.Code,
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

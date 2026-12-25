package localtaskstore

import (
	"encoding/json"
	"fmt"

	"hostlink/domain/task"
)

func (s *Store) Snapshot() (Snapshot, error) {
	var records []taskExecutionRecord
	if err := s.db.Order("updated_at ASC, id ASC").Find(&records).Error; err != nil {
		return Snapshot{}, fmt.Errorf("load task snapshot: %w", err)
	}

	var outboxRecords []outboxMessageRecord
	if err := s.db.Where("acked_at IS NULL").Find(&outboxRecords).Error; err != nil {
		return Snapshot{}, fmt.Errorf("load unacked outbox: %w", err)
	}

	snapshot := Snapshot{
		Tasks:              make([]TaskState, 0, len(records)),
		ReceivedNotStarted: make([]ReceivedNotStartedAttempt, 0),
		UnackedFinals:      make([]UnackedFinalSnapshot, 0),
		UnackedOutput:      make([]UnackedOutputRange, 0),
		SpoolStatus: SpoolStatus{
			ByteCap: s.spoolCapBytes,
		},
	}

	for _, record := range records {
		snapshot.Tasks = append(snapshot.Tasks, taskStateFromRecord(record))
		if record.Status == TaskStatusRunning {
			snapshot.RunningTask = &RunningTaskSnapshot{
				TaskID:             record.TaskID,
				ExecutionAttemptID: record.ExecutionAttemptID,
				StartedAt:          record.UpdatedAt,
				LastOutputSequence: map[string]int64{"stdout": 0, "stderr": 0},
			}
		}
		if record.Status == TaskStatusReceived {
			snapshot.ReceivedNotStarted = append(snapshot.ReceivedNotStarted, ReceivedNotStartedAttempt{
				TaskID:             record.TaskID,
				ExecutionAttemptID: record.ExecutionAttemptID,
				ReceivedAt:         record.CreatedAt,
			})
		}
	}

	for _, msg := range outboxRecords {
		switch msg.Type {
		case OutboxMessageTypeFinal:
			final := finalSnapshotFromOutboxRecord(msg)
			snapshot.UnackedFinals = append(snapshot.UnackedFinals, UnackedFinalSnapshot{
				MessageID:          msg.MessageID,
				TaskID:             msg.TaskID,
				ExecutionAttemptID: msg.ExecutionAttemptID,
				Status:             final.Status,
				ExitCode:           final.ExitCode,
				Output:             final.Output,
				Error:              final.Error,
				InterruptReason:    final.InterruptReason,
				OutputTruncated:    final.OutputTruncated,
				ErrorTruncated:     final.ErrorTruncated,
			})
		case OutboxMessageTypeOutput:
			snapshot.UnackedOutput = append(snapshot.UnackedOutput, UnackedOutputRange{
				TaskID:             msg.TaskID,
				ExecutionAttemptID: msg.ExecutionAttemptID,
				Stream:             msg.Stream,
				FirstSequence:      msg.Sequence,
				LastSequence:       msg.Sequence,
			})
		}
		snapshot.SpoolStatus.BytesUsed += msg.ByteCount
	}

	return snapshot, nil
}

type finalSnapshotPayload struct {
	Status          string `json:"status"`
	ExitCode        int    `json:"exit_code"`
	Output          string `json:"output"`
	Error           string `json:"error"`
	InterruptReason string `json:"interrupt_reason"`
	OutputTruncated bool   `json:"output_truncated"`
	ErrorTruncated  bool   `json:"error_truncated"`
}

func finalSnapshotFromOutboxRecord(record outboxMessageRecord) UnackedFinalSnapshot {
	snapshot := UnackedFinalSnapshot{
		MessageID:          record.MessageID,
		TaskID:             record.TaskID,
		ExecutionAttemptID: record.ExecutionAttemptID,
	}
	var payload finalSnapshotPayload
	if err := json.Unmarshal([]byte(record.Payload), &payload); err != nil {
		snapshot.Status = record.Payload
		return snapshot
	}
	snapshot.Status = payload.Status
	snapshot.ExitCode = payload.ExitCode
	snapshot.Output = payload.Output
	snapshot.InterruptReason = payload.InterruptReason
	snapshot.Error = payload.Error
	snapshot.OutputTruncated = payload.OutputTruncated
	snapshot.ErrorTruncated = payload.ErrorTruncated
	return snapshot
}

// UnackedFinalAttempts lists the attempts whose final is in the outbox and not yet acknowledged,
// newest first: the run ended, but the server may not have its result. The heartbeat reports
// them so their leases are not left to lapse while the result waits for delivery; with two
// finals for one task, the newest attempt is the one the server holds (selfhost #7740).
func (s *Store) UnackedFinalAttempts() ([]task.RunningAttempt, error) {
	var records []outboxMessageRecord
	err := s.db.Select("task_id", "execution_attempt_id").
		Where("acked_at IS NULL AND type = ?", OutboxMessageTypeFinal).
		Order("id DESC").Find(&records).Error
	if err != nil {
		return nil, fmt.Errorf("load unacked finals: %w", err)
	}
	attempts := make([]task.RunningAttempt, 0, len(records))
	for _, record := range records {
		attempts = append(attempts, task.RunningAttempt{TaskID: record.TaskID, ExecutionAttemptID: record.ExecutionAttemptID})
	}
	return attempts, nil
}

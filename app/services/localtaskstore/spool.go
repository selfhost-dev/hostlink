package localtaskstore

import (
	"hostlink/internal/telemetry"
	"time"

	"gorm.io/gorm"
)

func (s *Store) ensureTerminalReserveAvailable(tx *gorm.DB) error {
	used, err := s.totalUnackedBytes(tx)
	if err != nil {
		return err
	}
	if used+s.terminalReserveBytes > s.spoolCapBytes {
		return ErrTerminalReserveUnavailable
	}
	return nil
}

func (s *Store) enforceChunkCap(tx *gorm.DB) error {
	chunkCap := s.spoolCapBytes - s.terminalReserveBytes
	if chunkCap < 0 {
		chunkCap = 0
	}

	for {
		used, err := s.unackedBytesByType(tx, OutboxMessageTypeOutput)
		if err != nil {
			return err
		}
		if used <= chunkCap {
			return nil
		}
		rotated, err := s.rotateOldestChunk(tx)
		if err != nil {
			return err
		}
		if !rotated {
			return nil
		}
	}
}

func (s *Store) rotateChunksForTerminal(tx *gorm.DB, terminalBytes int64) error {
	for {
		used, err := s.totalUnackedBytes(tx)
		if err != nil {
			return err
		}
		if used+terminalBytes <= s.spoolCapBytes {
			return nil
		}
		rotated, err := s.rotateOldestChunk(tx)
		if err != nil {
			return err
		}
		if !rotated {
			return ErrTerminalReserveUnavailable
		}
	}
}

func (s *Store) rotateOldestChunk(tx *gorm.DB) (bool, error) {
	var oldest []outboxMessageRecord
	err := tx.Where("acked_at IS NULL AND type = ?", OutboxMessageTypeOutput).Order("created_at ASC, id ASC").Limit(1).Find(&oldest).Error
	if err != nil {
		return false, err
	}
	if len(oldest) == 0 {
		return false, nil
	}

	record := oldest[0]
	now := time.Now().UTC()
	if err := tx.Model(&record).Update("acked_at", now).Error; err != nil {
		return false, err
	}
	if err := s.markLocalOutputTruncated(tx, record.TaskID, record.ExecutionAttemptID); err != nil {
		return false, err
	}
	telemetry.Event("hostlink.local_store.output.rotated", map[string]any{
		"task_id":              record.TaskID,
		"execution_attempt_id": record.ExecutionAttemptID,
		"message_id":           record.MessageID,
		"stream":               record.Stream,
		"sequence":             record.Sequence,
	})
	telemetry.Metric("hostlink.local_store.output.rotated_chunks", 1, map[string]any{
		"task_id":              record.TaskID,
		"execution_attempt_id": record.ExecutionAttemptID,
		"message_id":           record.MessageID,
	})
	return true, nil
}

func (s *Store) markLocalOutputTruncated(tx *gorm.DB, taskID, executionAttemptID string) error {
	return s.upsertExecutionState(tx, taskExecutionRecord{
		TaskID:               taskID,
		ExecutionAttemptID:   executionAttemptID,
		Status:               TaskStatusRunning,
		LocalOutputTruncated: true,
	})
}

func (s *Store) totalUnackedBytes(tx *gorm.DB) (int64, error) {
	var total int64
	if err := tx.Model(&outboxMessageRecord{}).Where("acked_at IS NULL").Select("COALESCE(SUM(byte_count), 0)").Scan(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

func (s *Store) unackedBytesByType(tx *gorm.DB, messageType string) (int64, error) {
	var total int64
	if err := tx.Model(&outboxMessageRecord{}).Where("acked_at IS NULL AND type = ?", messageType).Select("COALESCE(SUM(byte_count), 0)").Scan(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

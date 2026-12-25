package localtaskstore

import (
	"errors"
	"fmt"
	"hostlink/internal/telemetry"
	"os"
	"path/filepath"
	"time"

	"hostlink/config/appconf"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

var ErrTerminalReserveUnavailable = errors.New("terminal reserve unavailable")

const (
	TaskStatusReceived    = "received"
	TaskStatusRunning     = "running"
	TaskStatusFinal       = "final"
	TaskStatusInterrupted = "interrupted"

	OutboxMessageTypeOutput = "output"
	OutboxMessageTypeFinal  = "final"
)

type TaskReceipt struct {
	TaskID             string
	ExecutionAttemptID string
}

type TaskState struct {
	ID                   uint
	Exists               bool
	TaskID               string
	ExecutionAttemptID   string
	Status               string
	ExitCode             int
	OutputTruncated      bool
	ErrorTruncated       bool
	LocalOutputTruncated bool
}

type OutputChunk struct {
	MessageID          string
	TaskID             string
	ExecutionAttemptID string
	Stream             string
	Sequence           int64
	Payload            string
	ByteCount          int64
}

type FinalResult struct {
	MessageID          string
	TaskID             string
	ExecutionAttemptID string
	Status             string
	ExitCode           int
	Payload            string
	OutputTruncated    bool
	ErrorTruncated     bool
}

type OutboxMessage struct {
	MessageID          string
	TaskID             string
	ExecutionAttemptID string
	Type               string
	Stream             string
	Sequence           int64
	Payload            string
	ByteCount          int64
}

type RunningTaskSnapshot struct {
	TaskID             string
	ExecutionAttemptID string
	StartedAt          time.Time
	LastOutputSequence map[string]int64
}

type ReceivedNotStartedAttempt struct {
	TaskID             string
	ExecutionAttemptID string
	ReceivedAt         time.Time
}

type UnackedFinalSnapshot struct {
	MessageID          string
	TaskID             string
	ExecutionAttemptID string
	Status             string
	ExitCode           int
	Output             string
	Error              string
	// InterruptReason is the structured reason of a final the agent synthesized (selfhost #7760).
	InterruptReason string
	OutputTruncated bool
	ErrorTruncated  bool
}

type UnackedOutputRange struct {
	TaskID             string
	ExecutionAttemptID string
	Stream             string
	FirstSequence      int64
	LastSequence       int64
	TruncatedLocally   bool
}

type SpoolStatus struct {
	BytesUsed        int64
	ByteCap          int64
	HasRotatedChunks bool
}

type Snapshot struct {
	RunningTask        *RunningTaskSnapshot
	ReceivedNotStarted []ReceivedNotStartedAttempt
	UnackedFinals      []UnackedFinalSnapshot
	UnackedOutput      []UnackedOutputRange
	SpoolStatus        SpoolStatus
	Tasks              []TaskState
}

type Config struct {
	Path                 string
	SpoolCapBytes        int64
	TerminalReserveBytes int64
}

type ReceiptStore interface {
	RecordReceived(TaskReceipt) (TaskState, error)
	RecordStarted(taskID, executionAttemptID string) error
	StartReceived(taskID, executionAttemptID string) (bool, error)
	TaskState(taskID, executionAttemptID string) (TaskState, error)
	DiscardReceived(taskID, executionAttemptID string) error
	Snapshot() (Snapshot, error)
}

type ResultOutbox interface {
	AppendOutputChunk(OutputChunk) error
	RecordFinal(FinalResult) error
	UnackedMessages() ([]OutboxMessage, error)
	UnackedMessage(messageID string) (OutboxMessage, bool, error)
	AckMessage(messageID string) error
	UnackedMessagesFrom(taskID, executionAttemptID, stream string, nextSequence int64) ([]OutboxMessage, error)
}

type Store struct {
	db                   *gorm.DB
	spoolCapBytes        int64
	terminalReserveBytes int64
}

type taskExecutionRecord struct {
	ID                   uint `gorm:"primaryKey"`
	TaskID               string
	ExecutionAttemptID   string
	Status               string
	ExitCode             int
	OutputTruncated      bool
	ErrorTruncated       bool
	LocalOutputTruncated bool
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

func (taskExecutionRecord) TableName() string {
	return "local_task_executions"
}

type outboxMessageRecord struct {
	ID                 uint `gorm:"primaryKey"`
	MessageID          string
	TaskID             string
	ExecutionAttemptID string
	Type               string
	Stream             string
	Sequence           int64
	Payload            string
	ByteCount          int64
	AckedAt            *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

func (outboxMessageRecord) TableName() string {
	return "local_task_outbox_messages"
}

func New(cfg Config) (*Store, error) {
	if cfg.Path == "" {
		return nil, fmt.Errorf("local task store path is required")
	}
	if cfg.SpoolCapBytes <= 0 {
		return nil, fmt.Errorf("local task store spool cap must be positive")
	}
	if cfg.TerminalReserveBytes <= 0 {
		return nil, fmt.Errorf("local task store terminal reserve must be positive")
	}
	if cfg.TerminalReserveBytes > cfg.SpoolCapBytes {
		return nil, fmt.Errorf("local task store terminal reserve cannot exceed spool cap")
	}

	if err := os.MkdirAll(filepath.Dir(cfg.Path), 0700); err != nil {
		return nil, fmt.Errorf("create local task store directory: %w", err)
	}

	// WAL mode: allows concurrent reads while a write is in progress, reducing
	// SQLITE_BUSY errors when the outbox flusher and task start race.
	// busy_timeout: retry for up to 5s on a locked database instead of returning
	// SQLITE_BUSY immediately — handles the brief window after a long task
	// completes before the next task begins writing.
	dsn := cfg.Path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		return nil, fmt.Errorf("open local task store: %w", err)
	}

	// Single connection: SQLite WAL still serializes writers; multiple pool
	// connections don't help and can each hold their own lock.
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}

	store := &Store{
		db:                   db,
		spoolCapBytes:        cfg.SpoolCapBytes,
		terminalReserveBytes: cfg.TerminalReserveBytes,
	}
	if err := store.migrate(); err != nil {
		_ = store.Close()
		return nil, err
	}

	return store, nil
}

func NewDefault() (*Store, error) {
	return New(Config{
		Path:                 appconf.LocalTaskStorePath(),
		SpoolCapBytes:        appconf.LocalTaskStoreSpoolCapBytes(),
		TerminalReserveBytes: appconf.LocalTaskStoreTerminalReserveBytes(),
	})
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	db, err := s.db.DB()
	if err != nil {
		return err
	}
	return db.Close()
}

func (s *Store) migrate() error {
	if err := s.db.AutoMigrate(&taskExecutionRecord{}, &outboxMessageRecord{}); err != nil {
		return fmt.Errorf("migrate local task store: %w", err)
	}
	if err := s.db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_local_task_executions_attempt ON local_task_executions(task_id, execution_attempt_id)").Error; err != nil {
		return fmt.Errorf("migrate local task execution index: %w", err)
	}
	if err := s.db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_local_task_outbox_message_id ON local_task_outbox_messages(message_id)").Error; err != nil {
		return fmt.Errorf("migrate local task outbox index: %w", err)
	}
	return nil
}

func (s *Store) RecordReceived(receipt TaskReceipt) (TaskState, error) {
	if receipt.TaskID == "" {
		return TaskState{}, fmt.Errorf("task ID is required")
	}
	if receipt.ExecutionAttemptID == "" {
		return TaskState{}, fmt.Errorf("execution attempt ID is required")
	}

	var state TaskState
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := s.ensureTerminalReserveAvailable(tx); err != nil {
			return err
		}

		var existing []taskExecutionRecord
		err := tx.Where("task_id = ? AND execution_attempt_id = ?", receipt.TaskID, receipt.ExecutionAttemptID).Limit(1).Find(&existing).Error
		if err != nil {
			return err
		}
		if len(existing) > 0 {
			state = taskStateFromRecord(existing[0])
			return nil
		}

		record := taskExecutionRecord{
			TaskID:             receipt.TaskID,
			ExecutionAttemptID: receipt.ExecutionAttemptID,
			Status:             TaskStatusReceived,
		}
		if err := tx.Create(&record).Error; err != nil {
			return err
		}
		state = taskStateFromRecord(record)
		return nil
	})
	if err != nil {
		return TaskState{}, fmt.Errorf("record task receipt: %w", err)
	}
	return state, nil
}

func (s *Store) TaskState(taskID, executionAttemptID string) (TaskState, error) {
	query := s.db.Where("task_id = ?", taskID)
	if executionAttemptID != "" {
		query = query.Where("execution_attempt_id = ?", executionAttemptID)
	}

	var records []taskExecutionRecord
	err := query.Order("updated_at DESC, id DESC").Limit(1).Find(&records).Error
	if err != nil {
		return TaskState{}, fmt.Errorf("load task state: %w", err)
	}
	if len(records) == 0 {
		return TaskState{}, nil
	}
	return taskStateFromRecord(records[0]), nil
}

func (s *Store) RecordStarted(taskID, executionAttemptID string) error {
	if taskID == "" {
		return fmt.Errorf("task ID is required")
	}
	if executionAttemptID == "" {
		return fmt.Errorf("execution attempt ID is required")
	}

	return s.db.Transaction(func(tx *gorm.DB) error {
		return s.upsertExecutionState(tx, taskExecutionRecord{
			TaskID:             taskID,
			ExecutionAttemptID: executionAttemptID,
			Status:             TaskStatusRunning,
		})
	})
}

func (s *Store) AppendOutputChunk(chunk OutputChunk) error {
	if err := validateOutputChunk(chunk); err != nil {
		return err
	}

	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := s.upsertExecutionState(tx, taskExecutionRecord{
			TaskID:             chunk.TaskID,
			ExecutionAttemptID: chunk.ExecutionAttemptID,
			Status:             TaskStatusRunning,
		}); err != nil {
			return err
		}

		record := outboxMessageRecord{
			MessageID:          chunk.MessageID,
			TaskID:             chunk.TaskID,
			ExecutionAttemptID: chunk.ExecutionAttemptID,
			Type:               OutboxMessageTypeOutput,
			Stream:             chunk.Stream,
			Sequence:           chunk.Sequence,
			Payload:            chunk.Payload,
			ByteCount:          chunk.ByteCount,
		}
		if err := tx.Create(&record).Error; err != nil {
			return err
		}
		return s.enforceChunkCap(tx)
	})
	if err == nil {
		s.emitOutboxMetrics(chunk.TaskID, chunk.ExecutionAttemptID)
	}
	return err
}

func (s *Store) RecordFinal(result FinalResult) error {
	if err := validateFinalResult(result); err != nil {
		return err
	}

	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := s.rotateChunksForTerminal(tx, int64(len(result.Payload))); err != nil {
			return err
		}

		if err := s.upsertExecutionState(tx, taskExecutionRecord{
			TaskID:             result.TaskID,
			ExecutionAttemptID: result.ExecutionAttemptID,
			Status:             TaskStatusFinal,
			ExitCode:           result.ExitCode,
			OutputTruncated:    result.OutputTruncated,
			ErrorTruncated:     result.ErrorTruncated,
		}); err != nil {
			return err
		}

		record := outboxMessageRecord{
			MessageID:          result.MessageID,
			TaskID:             result.TaskID,
			ExecutionAttemptID: result.ExecutionAttemptID,
			Type:               OutboxMessageTypeFinal,
			Payload:            result.Payload,
			ByteCount:          int64(len(result.Payload)),
		}
		return tx.Create(&record).Error
	})
	if err == nil {
		s.emitOutboxMetrics(result.TaskID, result.ExecutionAttemptID)
	}
	return err
}

func (s *Store) UnackedMessages() ([]OutboxMessage, error) {
	var records []outboxMessageRecord
	if err := s.db.Where("acked_at IS NULL").Order("created_at ASC, id ASC").Find(&records).Error; err != nil {
		return nil, fmt.Errorf("load unacked messages: %w", err)
	}

	messages := make([]OutboxMessage, 0, len(records))
	for _, record := range records {
		messages = append(messages, outboxMessageFromRecord(record))
	}
	return messages, nil
}

func (s *Store) UnackedMessage(messageID string) (OutboxMessage, bool, error) {
	var records []outboxMessageRecord
	err := s.db.Where("message_id = ? AND acked_at IS NULL", messageID).Limit(1).Find(&records).Error
	if err != nil {
		return OutboxMessage{}, false, fmt.Errorf("load unacked message: %w", err)
	}
	if len(records) == 0 {
		return OutboxMessage{}, false, nil
	}
	return outboxMessageFromRecord(records[0]), true, nil
}

func (s *Store) AckMessage(messageID string) error {
	if messageID == "" {
		return fmt.Errorf("message ID is required")
	}
	now := time.Now().UTC()
	if err := s.db.Model(&outboxMessageRecord{}).Where("message_id = ? AND acked_at IS NULL", messageID).Update("acked_at", now).Error; err != nil {
		return fmt.Errorf("ack message: %w", err)
	}
	s.emitOutboxMetrics("", "")
	return nil
}

// DiscardReceived removes the record of an attempt the server discarded on reconnect, while it
// still says received. A record that has started since keeps its run's state: the discard only
// covers an attempt that never started (selfhost #7814).
func (s *Store) DiscardReceived(taskID, executionAttemptID string) error {
	return s.db.Where("task_id = ? AND execution_attempt_id = ? AND status = ?", taskID, executionAttemptID, TaskStatusReceived).
		Delete(&taskExecutionRecord{}).Error
}

func (s *Store) UnackedMessagesFrom(taskID, executionAttemptID, stream string, nextSequence int64) ([]OutboxMessage, error) {
	var records []outboxMessageRecord
	if err := s.db.Where("task_id = ? AND execution_attempt_id = ? AND stream = ? AND sequence >= ? AND acked_at IS NULL",
		taskID, executionAttemptID, stream, nextSequence).Find(&records).Error; err != nil {
		return nil, err
	}
	messages := make([]OutboxMessage, len(records))
	for i, r := range records {
		messages[i] = outboxMessageFromRecord(r)
	}
	return messages, nil
}

func (s *Store) upsertExecutionState(tx *gorm.DB, next taskExecutionRecord) error {
	var existing []taskExecutionRecord
	err := tx.Where("task_id = ? AND execution_attempt_id = ?", next.TaskID, next.ExecutionAttemptID).Limit(1).Find(&existing).Error
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		return tx.Create(&next).Error
	}

	// A late start record, an adoption or output racing the final never moves the record back:
	// it keeps its status and exit code, and only the truncation flags are added.
	record := existing[0]
	updates := map[string]any{"status": record.Status}
	if statusRank(next.Status) > statusRank(record.Status) {
		updates["status"] = next.Status
		if next.ExitCode != 0 {
			updates["exit_code"] = next.ExitCode
		}
	}
	if next.OutputTruncated {
		updates["output_truncated"] = true
	}
	if next.ErrorTruncated {
		updates["error_truncated"] = true
	}
	if next.LocalOutputTruncated {
		updates["local_output_truncated"] = true
	}
	return tx.Model(&record).Updates(updates).Error
}

func validateOutputChunk(chunk OutputChunk) error {
	if chunk.MessageID == "" {
		return fmt.Errorf("message ID is required")
	}
	if chunk.TaskID == "" {
		return fmt.Errorf("task ID is required")
	}
	if chunk.ExecutionAttemptID == "" {
		return fmt.Errorf("execution attempt ID is required")
	}
	if chunk.Stream == "" {
		return fmt.Errorf("stream is required")
	}
	if chunk.Sequence <= 0 {
		return fmt.Errorf("sequence must be positive")
	}
	if chunk.ByteCount < 0 {
		return fmt.Errorf("byte count cannot be negative")
	}
	return nil
}

func validateFinalResult(result FinalResult) error {
	if result.MessageID == "" {
		return fmt.Errorf("message ID is required")
	}
	if result.TaskID == "" {
		return fmt.Errorf("task ID is required")
	}
	if result.ExecutionAttemptID == "" {
		return fmt.Errorf("execution attempt ID is required")
	}
	if result.Status == "" {
		return fmt.Errorf("status is required")
	}
	return nil
}

func taskStateFromRecord(record taskExecutionRecord) TaskState {
	return TaskState{
		ID:                   record.ID,
		Exists:               true,
		TaskID:               record.TaskID,
		ExecutionAttemptID:   record.ExecutionAttemptID,
		Status:               record.Status,
		ExitCode:             record.ExitCode,
		OutputTruncated:      record.OutputTruncated,
		ErrorTruncated:       record.ErrorTruncated,
		LocalOutputTruncated: record.LocalOutputTruncated,
	}
}

func outboxMessageFromRecord(record outboxMessageRecord) OutboxMessage {
	return OutboxMessage{
		MessageID:          record.MessageID,
		TaskID:             record.TaskID,
		ExecutionAttemptID: record.ExecutionAttemptID,
		Type:               record.Type,
		Stream:             record.Stream,
		Sequence:           record.Sequence,
		Payload:            record.Payload,
		ByteCount:          record.ByteCount,
	}
}

func (s *Store) emitOutboxMetrics(taskID, executionAttemptID string) {
	messages, err := s.UnackedMessages()
	if err != nil {
		return
	}
	var bytesUsed int64
	var finalsPending int64
	for _, message := range messages {
		bytesUsed += message.ByteCount
		if message.Type == OutboxMessageTypeFinal {
			finalsPending++
		}
	}
	fields := map[string]any{}
	if taskID != "" {
		fields["task_id"] = taskID
	}
	if executionAttemptID != "" {
		fields["execution_attempt_id"] = executionAttemptID
	}
	telemetry.Metric("hostlink.local_store.outbox.pending_messages", len(messages), fields)
	telemetry.Metric("hostlink.local_store.outbox.pending_bytes", bytesUsed, fields)
	telemetry.Metric("hostlink.local_store.outbox.pending_finals", finalsPending, fields)
}

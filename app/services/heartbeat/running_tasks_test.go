package heartbeat

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"hostlink/domain/task"
	"hostlink/internal/apiserver"
	"hostlink/internal/slowrequest"
)

type fakeRunningTasks struct {
	mu       sync.Mutex
	attempts []task.RunningAttempt
}

func (f *fakeRunningTasks) RunningTasks() []task.RunningAttempt {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]task.RunningAttempt{}, f.attempts...)
}

func (f *fakeRunningTasks) set(attempts []task.RunningAttempt) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts = attempts
}

func setupReportingService(runner RunningTaskLister) (*heartbeatService, *MockAPIServer, *MockAgentState) {
	mockSvr := new(MockAPIServer)
	agentstate := new(MockAgentState)
	service := NewWithDependencies(mockSvr, agentstate, WithRunningTasks(runner))
	service.slowCounts = slowrequest.NewCounts()
	agentstate.On("GetAgentID").Return("agent-123")
	return service, mockSvr, agentstate
}

// TestSend_ReportsTheRunningTasks - the server renews only the attempts named
// (selfhost #7740).
func TestSend_ReportsTheRunningTasks(t *testing.T) {
	running := []task.RunningAttempt{
		{TaskID: "tsk_polled", ExecutionAttemptID: "att_polled"},
		{TaskID: "tsk_pushed", ExecutionAttemptID: "att_pushed"},
	}
	service, mockSvr, _ := setupReportingService(&fakeRunningTasks{attempts: running})
	mockSvr.On("Heartbeat", mock.Anything, "agent-123", apiserver.HeartbeatRequest{RunningTasks: running}).Return(&apiserver.HeartbeatResponse{}, nil).Once()

	_, err := service.Send()

	require.NoError(t, err)
	mockSvr.AssertExpectations(t)
}

// TestSend_ReportsAnEmptyListWhenNothingRuns - the key is sent on every
// heartbeat; [] tells the server nothing runs.
func TestSend_ReportsAnEmptyListWhenNothingRuns(t *testing.T) {
	service, mockSvr, _ := setupReportingService(&fakeRunningTasks{})
	mockSvr.On("Heartbeat", mock.Anything, "agent-123", mock.MatchedBy(func(req apiserver.HeartbeatRequest) bool {
		return req.RunningTasks != nil && len(req.RunningTasks) == 0
	})).Return(&apiserver.HeartbeatResponse{}, nil).Once()

	_, err := service.Send()

	require.NoError(t, err)
	mockSvr.AssertExpectations(t)
}

// TestSend_ReportsTheListAsItIsAtEachHeartbeat - each heartbeat asks the
// runner again.
func TestSend_ReportsTheListAsItIsAtEachHeartbeat(t *testing.T) {
	runner := &fakeRunningTasks{attempts: []task.RunningAttempt{{TaskID: "tsk_a", ExecutionAttemptID: "att_a"}}}
	service, mockSvr, _ := setupReportingService(runner)
	mockSvr.On("Heartbeat", mock.Anything, "agent-123", apiserver.HeartbeatRequest{RunningTasks: []task.RunningAttempt{{TaskID: "tsk_a", ExecutionAttemptID: "att_a"}}}).Return(&apiserver.HeartbeatResponse{}, nil).Once()
	mockSvr.On("Heartbeat", mock.Anything, "agent-123", apiserver.HeartbeatRequest{RunningTasks: []task.RunningAttempt{}}).Return(&apiserver.HeartbeatResponse{}, nil).Once()

	_, err := service.Send()
	require.NoError(t, err)
	runner.set(nil)
	_, err = service.Send()
	require.NoError(t, err)

	mockSvr.AssertExpectations(t)
}

// TestSend_LeavesOutAnAttemptWithoutAnID - the server cannot match it.
func TestSend_LeavesOutAnAttemptWithoutAnID(t *testing.T) {
	service, mockSvr, _ := setupReportingService(&fakeRunningTasks{attempts: []task.RunningAttempt{
		{TaskID: "tsk_a", ExecutionAttemptID: "att_a"},
		{TaskID: "tsk_polled"},
	}})
	mockSvr.On("Heartbeat", mock.Anything, "agent-123", apiserver.HeartbeatRequest{RunningTasks: []task.RunningAttempt{{TaskID: "tsk_a", ExecutionAttemptID: "att_a"}}}).Return(&apiserver.HeartbeatResponse{}, nil).Once()

	_, err := service.Send()

	require.NoError(t, err)
	mockSvr.AssertExpectations(t)
}

// TestSend_ReportsNothingOverTheCap - over 33 the key is omitted, so the
// server renews every lease as before instead of letting attempts lapse.
func TestSend_ReportsNothingOverTheCap(t *testing.T) {
	attempts := make([]task.RunningAttempt, 0, task.MaxReportedAttempts+1)
	for i := 0; i <= task.MaxReportedAttempts; i++ {
		attempts = append(attempts, task.RunningAttempt{TaskID: fmt.Sprintf("tsk_%02d", i), ExecutionAttemptID: fmt.Sprintf("att_%02d", i)})
	}
	service, mockSvr, _ := setupReportingService(&fakeRunningTasks{attempts: attempts})
	mockSvr.On("Heartbeat", mock.Anything, "agent-123", mock.MatchedBy(func(req apiserver.HeartbeatRequest) bool {
		return req.RunningTasks == nil
	})).Return(&apiserver.HeartbeatResponse{}, nil).Once()

	_, err := service.Send()

	require.NoError(t, err)
	mockSvr.AssertExpectations(t)
}

func TestSend_ReportsExactlyTheCap(t *testing.T) {
	attempts := make([]task.RunningAttempt, 0, task.MaxReportedAttempts)
	for i := 0; i < task.MaxReportedAttempts; i++ {
		attempts = append(attempts, task.RunningAttempt{TaskID: fmt.Sprintf("tsk_%02d", i), ExecutionAttemptID: fmt.Sprintf("att_%02d", i)})
	}
	service, mockSvr, _ := setupReportingService(&fakeRunningTasks{attempts: attempts})
	mockSvr.On("Heartbeat", mock.Anything, "agent-123", apiserver.HeartbeatRequest{RunningTasks: attempts}).Return(&apiserver.HeartbeatResponse{}, nil).Once()

	_, err := service.Send()

	require.NoError(t, err)
	mockSvr.AssertExpectations(t)
}

func TestSend_WithoutARunnerSendsNoReport(t *testing.T) {
	service, mockSvr, agentstate := setupTestService()
	agentstate.On("GetAgentID").Return("agent-123")
	mockSvr.On("Heartbeat", mock.Anything, "agent-123", noReport).Return(&apiserver.HeartbeatResponse{}, nil).Once()

	_, err := service.Send()

	assert.NoError(t, err)
	mockSvr.AssertExpectations(t)
}

type fakeUnackedFinals struct {
	attempts []task.RunningAttempt
	err      error
}

func (f fakeUnackedFinals) UnackedFinalAttempts() ([]task.RunningAttempt, error) {
	return f.attempts, f.err
}

func setupReportingServiceWithFinals(runner RunningTaskLister, finals UnackedFinalLister) (*heartbeatService, *MockAPIServer) {
	mockSvr := new(MockAPIServer)
	agentstate := new(MockAgentState)
	service := NewWithDependencies(mockSvr, agentstate, WithRunningTasks(runner), WithUnackedFinals(finals))
	service.slowCounts = slowrequest.NewCounts()
	agentstate.On("GetAgentID").Return("agent-123")
	return service, mockSvr
}

// TestSend_ReportsAnAttemptWhoseFinalIsNotAcknowledged - the run ended but the
// server may not have its result yet; its lease must not lapse.
func TestSend_ReportsAnAttemptWhoseFinalIsNotAcknowledged(t *testing.T) {
	service, mockSvr := setupReportingServiceWithFinals(
		&fakeRunningTasks{attempts: []task.RunningAttempt{{TaskID: "tsk_b", ExecutionAttemptID: "att_b2"}}},
		fakeUnackedFinals{attempts: []task.RunningAttempt{
			{TaskID: "tsk_a", ExecutionAttemptID: "att_a"},
			{TaskID: "tsk_b", ExecutionAttemptID: "att_b1"},
		}},
	)
	mockSvr.On("Heartbeat", mock.Anything, "agent-123", apiserver.HeartbeatRequest{RunningTasks: []task.RunningAttempt{
		{TaskID: "tsk_a", ExecutionAttemptID: "att_a"},
		{TaskID: "tsk_b", ExecutionAttemptID: "att_b2"},
	}}).Return(&apiserver.HeartbeatResponse{}, nil).Once()

	_, err := service.Send()

	require.NoError(t, err)
	mockSvr.AssertExpectations(t)
}

// TestSend_ReportsNothingWhenTheUnacknowledgedFinalsCannotBeRead - a partial
// list could let a finished task's lease lapse; no report renews every lease.
func TestSend_ReportsNothingWhenTheUnacknowledgedFinalsCannotBeRead(t *testing.T) {
	service, mockSvr := setupReportingServiceWithFinals(
		&fakeRunningTasks{attempts: []task.RunningAttempt{{TaskID: "tsk_a", ExecutionAttemptID: "att_a"}}},
		fakeUnackedFinals{err: errors.New("database is locked")},
	)
	mockSvr.On("Heartbeat", mock.Anything, "agent-123", mock.MatchedBy(func(req apiserver.HeartbeatRequest) bool {
		return req.RunningTasks == nil
	})).Return(&apiserver.HeartbeatResponse{}, nil).Once()

	_, err := service.Send()

	require.NoError(t, err)
	mockSvr.AssertExpectations(t)
}

// TestSend_CountsUnacknowledgedFinalsTowardsTheCap - the cap applies to the
// merged list.
func TestSend_CountsUnacknowledgedFinalsTowardsTheCap(t *testing.T) {
	finals := make([]task.RunningAttempt, 0, task.MaxReportedAttempts)
	for i := 0; i < task.MaxReportedAttempts; i++ {
		finals = append(finals, task.RunningAttempt{TaskID: fmt.Sprintf("tsk_f%02d", i), ExecutionAttemptID: fmt.Sprintf("att_f%02d", i)})
	}
	service, mockSvr := setupReportingServiceWithFinals(
		&fakeRunningTasks{attempts: []task.RunningAttempt{{TaskID: "tsk_running", ExecutionAttemptID: "att_running"}}},
		fakeUnackedFinals{attempts: finals},
	)
	mockSvr.On("Heartbeat", mock.Anything, "agent-123", mock.MatchedBy(func(req apiserver.HeartbeatRequest) bool {
		return req.RunningTasks == nil
	})).Return(&apiserver.HeartbeatResponse{}, nil).Once()

	_, err := service.Send()

	require.NoError(t, err)
	mockSvr.AssertExpectations(t)
}

// TestNoteReportSkipLogsOnlyWhenTheReasonChanges - a lasting condition is logged once, not on
// every heartbeat; its end is logged once too.
func TestNoteReportSkipLogsOnlyWhenTheReasonChanges(t *testing.T) {
	service, _, _ := setupTestService()
	overCap := reportSkip{skipOverCap, "34 running tasks is over the report cap of 33"}
	unreadable := reportSkip{skipFinalsUnreadable, "unacknowledged finals not read (database is locked)"}

	assert.False(t, service.noteReportSkip(reportSkip{}), "nothing to log while reports go out")
	assert.True(t, service.noteReportSkip(overCap))
	assert.False(t, service.noteReportSkip(overCap))
	assert.True(t, service.noteReportSkip(unreadable))
	assert.True(t, service.noteReportSkip(reportSkip{}))
	assert.False(t, service.noteReportSkip(reportSkip{}))
}

// TestNoteReportSkipComparesTheCodeNotTheDetail - the count or the error text changes from beat
// to beat while the reason lasts; that must not log again.
func TestNoteReportSkipComparesTheCodeNotTheDetail(t *testing.T) {
	service, _, _ := setupTestService()

	assert.True(t, service.noteReportSkip(reportSkip{skipOverCap, "34 running tasks is over the report cap of 33"}))
	assert.False(t, service.noteReportSkip(reportSkip{skipOverCap, "35 running tasks is over the report cap of 33"}))
	assert.True(t, service.noteReportSkip(reportSkip{skipFinalsUnreadable, "unacknowledged finals not read (database is locked)"}))
	assert.False(t, service.noteReportSkip(reportSkip{skipFinalsUnreadable, "unacknowledged finals not read (disk I/O error)"}))
}

// TestSend_ReportsNothingWhileTheReportGateSaysSo - a run the previous agent process left that
// no report can name must not let its lease lapse (selfhost #7778).
func TestSend_ReportsNothingWhileTheReportGateSaysSo(t *testing.T) {
	mockSvr := new(MockAPIServer)
	agentstate := new(MockAgentState)
	reason := "leftover_task_alive"
	service := NewWithDependencies(mockSvr, agentstate,
		WithRunningTasks(&fakeRunningTasks{attempts: []task.RunningAttempt{{TaskID: "tsk_a", ExecutionAttemptID: "att_a"}}}),
		WithReportGate(func() string { return reason }))
	service.slowCounts = slowrequest.NewCounts()
	agentstate.On("GetAgentID").Return("agent-123")
	mockSvr.On("Heartbeat", mock.Anything, "agent-123", mock.MatchedBy(func(req apiserver.HeartbeatRequest) bool {
		return req.RunningTasks == nil
	})).Return(&apiserver.HeartbeatResponse{}, nil).Once()
	mockSvr.On("Heartbeat", mock.Anything, "agent-123", apiserver.HeartbeatRequest{RunningTasks: []task.RunningAttempt{{TaskID: "tsk_a", ExecutionAttemptID: "att_a"}}}).Return(&apiserver.HeartbeatResponse{}, nil).Once()

	_, err := service.Send()
	require.NoError(t, err)
	reason = ""
	_, err = service.Send()
	require.NoError(t, err)

	mockSvr.AssertExpectations(t)
}

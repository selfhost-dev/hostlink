package heartbeat

import (
	"context"
	"fmt"
	"sync"

	"hostlink/app/services/agentstate"
	"hostlink/config/appconf"
	"hostlink/domain/task"
	"hostlink/internal/apiserver"
	"hostlink/internal/slowrequest"
)

type Service interface {
	Send() ([]task.Task, error)
}

type heartbeatService struct {
	apiserver  apiserver.HeartbeatOperations
	agentstate agentstate.Operations
	// slowCounts is where the agent's slow control-plane requests accumulate
	// between heartbeats; each heartbeat carries and empties them.
	slowCounts *slowrequest.Counts
	// running is the task runner; each heartbeat reports the attempts it holds,
	// with the attempts whose final unackedFinals still holds.
	running       RunningTaskLister
	unackedFinals UnackedFinalLister
	reportGate    func() string
	// lastReportSkip is the code of why the last heartbeat sent no running_tasks ("" when it did).
	reportMu       sync.Mutex
	lastReportSkip string
}

func New(opts ...Option) (*heartbeatService, error) {
	return NewWithConf(opts...)
}

func NewWithConf(opts ...Option) (*heartbeatService, error) {
	state := agentstate.New(appconf.AgentStatePath())
	if err := state.Load(); err != nil {
		return nil, err
	}

	client, err := apiserver.NewHeartbeatClient()
	if err != nil {
		return nil, fmt.Errorf("failed to create api client: %w", err)
	}

	return applyOptions(&heartbeatService{
		apiserver:  client,
		agentstate: state,
		slowCounts: slowrequest.Default,
	}, opts), nil
}

func NewWithDependencies(
	apiserver apiserver.HeartbeatOperations,
	agentstate agentstate.Operations,
	opts ...Option,
) *heartbeatService {
	return applyOptions(&heartbeatService{
		apiserver:  apiserver,
		agentstate: agentstate,
		slowCounts: slowrequest.Default,
	}, opts)
}

func (s *heartbeatService) Send() ([]task.Task, error) {
	agentID := s.agentstate.GetAgentID()
	if agentID == "" {
		return nil, fmt.Errorf("agent not registered: missing agent ID")
	}

	slow := s.slowCounts.Drain()
	resp, err := s.apiserver.Heartbeat(context.Background(), agentID, apiserver.HeartbeatRequest{
		SlowRequests: slow,
		RunningTasks: s.runningTasksReport(),
	})
	if err != nil {
		// Not delivered: the next heartbeat carries them.
		s.slowCounts.Restore(slow)
		return nil, err
	}
	return resp.PendingTasks, nil
}

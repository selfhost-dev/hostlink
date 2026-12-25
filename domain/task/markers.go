package task

import "strconv"

// Environment entries that mark a task's processes, so an agent that restarted can find the
// runs its previous process left behind (tasks outlive the agent: they run in their own systemd
// scopes and the service uses KillMode=process) and match them to its local records
// (selfhost #7778).
const (
	EnvTaskID    = "HOSTLINK_TASK_ID"
	EnvAttemptID = "HOSTLINK_EXECUTION_ATTEMPT_ID"
	EnvAgentPID  = "HOSTLINK_AGENT_PID"
)

// MarkerEnv returns the marker entries for a run of the task attempt started by the agent
// process agentPID.
func MarkerEnv(taskID, executionAttemptID string, agentPID int) []string {
	return []string{
		EnvTaskID + "=" + taskID,
		EnvAttemptID + "=" + executionAttemptID,
		EnvAgentPID + "=" + strconv.Itoa(agentPID),
	}
}

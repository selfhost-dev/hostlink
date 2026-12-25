package localtaskstore

// statusRank orders a record's states: received, then running, then ended (final or
// interrupted). A write moves a record forward only; an ended record keeps its status and exit
// code, the first end winning (selfhost #7814).
func statusRank(status string) int {
	switch status {
	case TaskStatusRunning:
		return 1
	case TaskStatusFinal, TaskStatusInterrupted:
		return 2
	default:
		return 0
	}
}

package task

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReportableAttemptsKeepsAttemptsWithBothIDs(t *testing.T) {
	reportable, complete := ReportableAttempts([]RunningAttempt{
		{TaskID: "tsk_a", ExecutionAttemptID: "att_a"},
		{TaskID: "tsk_b", ExecutionAttemptID: "att_b"},
	})

	assert.True(t, complete)
	assert.Equal(t, []RunningAttempt{
		{TaskID: "tsk_a", ExecutionAttemptID: "att_a"},
		{TaskID: "tsk_b", ExecutionAttemptID: "att_b"},
	}, reportable)
}

func TestReportableAttemptsDropsAnAttemptWithoutAnIDAndSaysTheListIsIncomplete(t *testing.T) {
	reportable, complete := ReportableAttempts([]RunningAttempt{
		{TaskID: "tsk_a", ExecutionAttemptID: "att_a"},
		{TaskID: "tsk_polled"},
	})

	assert.False(t, complete)
	assert.Equal(t, []RunningAttempt{{TaskID: "tsk_a", ExecutionAttemptID: "att_a"}}, reportable)
}

func TestReportableAttemptsOfNothingIsAnEmptyCompleteList(t *testing.T) {
	reportable, complete := ReportableAttempts(nil)

	assert.True(t, complete)
	assert.NotNil(t, reportable)
	assert.Empty(t, reportable)
}

func TestMergeAttemptsAddsTheTasksPrimaryDoesNotName(t *testing.T) {
	merged := MergeAttempts(
		[]RunningAttempt{{TaskID: "tsk_b", ExecutionAttemptID: "att_b2"}},
		[]RunningAttempt{{TaskID: "tsk_b", ExecutionAttemptID: "att_b1"}, {TaskID: "tsk_a", ExecutionAttemptID: "att_a"}},
	)

	assert.Equal(t, []RunningAttempt{
		{TaskID: "tsk_a", ExecutionAttemptID: "att_a"},
		{TaskID: "tsk_b", ExecutionAttemptID: "att_b2"},
	}, merged)
}

func TestMergeAttemptsOfNothingIsAnEmptyList(t *testing.T) {
	merged := MergeAttempts(nil, nil)

	assert.NotNil(t, merged)
	assert.Empty(t, merged)
}

func TestUnionAttemptsKeepsEveryDistinctPair(t *testing.T) {
	union := UnionAttempts(
		[]RunningAttempt{{TaskID: "tsk_b", ExecutionAttemptID: "att_b1"}, {TaskID: "tsk_a", ExecutionAttemptID: "att_a"}},
		[]RunningAttempt{{TaskID: "tsk_b", ExecutionAttemptID: "att_b2"}, {TaskID: "tsk_a", ExecutionAttemptID: "att_a"}},
	)

	assert.Equal(t, []RunningAttempt{
		{TaskID: "tsk_a", ExecutionAttemptID: "att_a"},
		{TaskID: "tsk_b", ExecutionAttemptID: "att_b1"},
		{TaskID: "tsk_b", ExecutionAttemptID: "att_b2"},
	}, union)
}

func TestUnionAttemptsOfNothingIsAnEmptyList(t *testing.T) {
	union := UnionAttempts()

	assert.NotNil(t, union)
	assert.Empty(t, union)
}

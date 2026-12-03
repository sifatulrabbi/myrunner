package githubscaleset_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/sifatulrabbi/myrunner/internal/myrunner"
	"github.com/sifatulrabbi/myrunner/internal/myrunner/githubscaleset"
)

func TestToMessageCarriesStatisticsAndJobLifecycle(t *testing.T) {
	queued := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	base := scaleset.JobMessageBase{
		JobID:          "job-1",
		OwnerName:      "sifatulrabbi",
		RepositoryName: "myrunner-canary",
		JobWorkflowRef: "sifatulrabbi/myrunner-canary/.github/workflows/canary.yml@refs/heads/main",
		WorkflowRunID:  42,
		EventName:      "push",
		QueueTime:      queued,
	}
	started := base
	started.RunnerAssignTime = queued.Add(9 * time.Second)

	got := githubscaleset.ToMessage(&scaleset.RunnerScaleSetMessage{
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2},
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: base}},
		JobStartedMessages:   []*scaleset.JobStarted{{RunnerName: "myrunner-canary-1a2b3c4d", JobMessageBase: started}},
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: "myrunner-canary-1a2b3c4d", Result: "canceled", JobMessageBase: started}},
	})

	job := myrunner.Job{ID: "job-1", Repository: "sifatulrabbi/myrunner-canary", WorkflowRef: base.JobWorkflowRef, WorkflowRunID: 42, EventName: "push", QueueTime: queued}
	onRunner := job
	onRunner.RunnerName = "myrunner-canary-1a2b3c4d"
	onRunner.AssignTime = started.RunnerAssignTime
	completed := onRunner
	completed.Result = "canceled"
	want := myrunner.Message{
		Statistics: &myrunner.Statistics{TotalAssignedJobs: 2},
		Assigned:   []myrunner.Job{job},
		Started:    []myrunner.Job{onRunner},
		Completed:  []myrunner.Job{completed},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestToMessageOfAnEmptyPollHasNoStatistics(t *testing.T) {
	if got := githubscaleset.ToMessage(nil); !reflect.DeepEqual(got, myrunner.Message{}) {
		t.Fatalf("got %+v", got)
	}
}

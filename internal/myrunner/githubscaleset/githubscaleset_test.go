package githubscaleset

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/sifatulrabbi/myrunner/internal/myrunner"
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

	got := toMessage(&scaleset.RunnerScaleSetMessage{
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
	if got := toMessage(nil); !reflect.DeepEqual(got, myrunner.Message{}) {
		t.Fatalf("got %+v", got)
	}
}

type fakeAcquirer struct {
	acquired [][]int64
	err      error
}

func (f *fakeAcquirer) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	f.acquired = append(f.acquired, ids)
	return ids, f.err
}

func TestScalerAcquiresAvailableJobsBeforeHandingOnTheMessage(t *testing.T) {
	acquirer := &fakeAcquirer{}
	var handled []myrunner.Message
	s := scaler{jobs: acquirer, handle: func(_ context.Context, msg myrunner.Message) error {
		if len(acquirer.acquired) == 0 {
			t.Error("handled the message before acquiring its jobs")
		}
		handled = append(handled, msg)
		return nil
	}}

	err := s.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2},
		JobAvailableMessages: []*scaleset.JobAvailable{{RunnerRequestID: 7}, {RunnerRequestID: 8}},
	})

	if err != nil || !reflect.DeepEqual(acquirer.acquired, [][]int64{{7, 8}}) || len(handled) != 1 || handled[0].Statistics.TotalAssignedJobs != 2 {
		t.Fatalf("err %v, acquired %v, handled %+v", err, acquirer.acquired, handled)
	}
}

func TestScalerDoesNotAcquireOnAPollWithoutAvailableJobs(t *testing.T) {
	acquirer := &fakeAcquirer{}
	s := scaler{jobs: acquirer, handle: func(context.Context, myrunner.Message) error { return nil }}

	if err := s.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{}); err != nil || len(acquirer.acquired) != 0 {
		t.Fatalf("err %v, acquired %v", err, acquirer.acquired)
	}
}

func TestScalerThatCannotAcquireJobsFailsWithoutHandlingTheMessage(t *testing.T) {
	acquirer := &fakeAcquirer{err: errors.New("409 conflict")}
	s := scaler{jobs: acquirer, handle: func(context.Context, myrunner.Message) error {
		t.Error("handled a message whose jobs were not acquired")
		return nil
	}}

	err := s.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{JobAvailableMessages: []*scaleset.JobAvailable{{RunnerRequestID: 7}}})

	if err == nil || !strings.Contains(err.Error(), "409 conflict") {
		t.Fatalf("err %v", err)
	}
}

func TestRemoveRunnerErrorSaysBusyWhenTheJobIsStillRunning(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		wantBusy bool
		wantNil  bool
	}{
		{"removed", nil, false, true},
		{"job still running", fmt.Errorf("request DELETE failed: %w: runner is busy", scaleset.JobStillRunningError), true, false},
		{"already gone", fmt.Errorf("request DELETE failed: %w: no such agent", scaleset.RunnerNotFoundError), false, true},
		{"other", errors.New("502 bad gateway"), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := removeRunnerError(tc.err)
			if errors.Is(err, myrunner.ErrRunnerBusy) != tc.wantBusy || (err == nil) != tc.wantNil {
				t.Fatalf("removeRunnerError(%v) = %v", tc.err, err)
			}
		})
	}
}

func TestScaleSetSettingsDriftIsDetected(t *testing.T) {
	want := desiredScaleSet("myrunner-canary", 1)
	for _, tc := range []struct {
		name  string
		edit  func(*scaleset.RunnerScaleSet)
		drift bool
	}{
		{"as created", func(*scaleset.RunnerScaleSet) {}, false},
		{"label type filled in by the service", func(s *scaleset.RunnerScaleSet) {
			s.Labels = []scaleset.Label{{Type: "System", Name: "myrunner-canary"}}
		}, false},
		{"extra label", func(s *scaleset.RunnerScaleSet) { s.Labels = append(s.Labels, scaleset.Label{Name: "gpu"}) }, true},
		{"renamed label", func(s *scaleset.RunnerScaleSet) { s.Labels = []scaleset.Label{{Name: "old"}} }, true},
		{"runner updates enabled", func(s *scaleset.RunnerScaleSet) { s.RunnerSetting.DisableUpdate = false }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			existing := desiredScaleSet("myrunner-canary", 1)
			existing.ID = 1
			tc.edit(existing)
			if got := drifted(existing, want); got != tc.drift {
				t.Fatalf("drifted = %v, want %v", got, tc.drift)
			}
		})
	}
}

func TestListenerLoggerKeepsWarningsButDropsPerPollInfo(t *testing.T) {
	var out bytes.Buffer
	log := quieter(slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})), slog.LevelWarn)

	log.Info("Getting next message")
	log.Warn("session expired")

	if s := out.String(); strings.Contains(s, "Getting next message") || !strings.Contains(s, "session expired") {
		t.Fatalf("logged %q", s)
	}
}

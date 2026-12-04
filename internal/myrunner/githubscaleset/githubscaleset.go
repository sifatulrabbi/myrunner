package githubscaleset

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/sifatulrabbi/myrunner/internal/githubapp"
	"github.com/sifatulrabbi/myrunner/internal/myrunner"
)

const (
	defaultRunnerGroupID = 1
	runnerWorkFolder     = "_work"
)

type GitHub struct {
	app     githubapp.App
	now     func() time.Time
	owner   string
	version string
	logger  *slog.Logger
}

func New(app githubapp.App, owner, version string, now func() time.Time, logger *slog.Logger) *GitHub {
	return &GitHub{app: app, now: now, owner: owner, version: version, logger: logger}
}

var _ myrunner.GitHub = (*GitHub)(nil)

func (g *GitHub) ScaleSet(ctx context.Context, cfg myrunner.ScaleSetConfig) (myrunner.ScaleSet, error) {
	jwt := scaleset.JWTProviderFunc(func(context.Context) (string, error) { return g.app.JWT(g.now()) })
	client, err := scaleset.NewClientWithJWTProvider(scaleset.ClientWithJWTProviderConfig{
		GitHubConfigURL: cfg.URL,
		InstallationID:  cfg.InstallationID,
		SystemInfo:      g.systemInfo(0),
	}, jwt)
	if err != nil {
		return nil, fmt.Errorf("scale set %s: %w", cfg.Name, err)
	}
	groupID, err := runnerGroupID(ctx, client, cfg.RunnerGroup)
	if err != nil {
		return nil, fmt.Errorf("scale set %s: %w", cfg.Name, err)
	}
	want := desiredScaleSet(cfg.Name, groupID)
	existing, err := client.GetRunnerScaleSet(ctx, groupID, cfg.Name)
	if err != nil {
		return nil, fmt.Errorf("scale set %s: look up: %w", cfg.Name, err)
	}
	switch {
	case existing == nil:
		existing, err = client.CreateRunnerScaleSet(ctx, want)
		if err != nil {
			return nil, fmt.Errorf("scale set %s: create: %w", cfg.Name, err)
		}
		g.logger.Info("scale set created on GitHub", "scale_set", cfg.Name, "scale_set_id", existing.ID)
	case drifted(existing, want):
		if _, err := client.UpdateRunnerScaleSet(ctx, existing.ID, want); err != nil {
			return nil, fmt.Errorf("scale set %s: update labels and runner settings: %w", cfg.Name, err)
		}
		g.logger.Info("scale set settings updated on GitHub", "scale_set", cfg.Name, "scale_set_id", existing.ID)
	}
	client.SetSystemInfo(g.systemInfo(existing.ID))
	apiURL, err := restAPIURL(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("scale set %s: %w", cfg.Name, err)
	}
	scope, err := repoScopeOf(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("scale set %s: %w", cfg.Name, err)
	}
	runs := workflowRuns{scope: scope, apiURL: apiURL, app: g.app, installationID: cfg.InstallationID, http: &http.Client{Timeout: time.Minute}, now: g.now}
	return &scaleSet{client: client, id: existing.ID, owner: g.owner, runs: runs, logger: g.logger.With("scale_set", cfg.Name)}, nil
}

func desiredScaleSet(name string, groupID int) *scaleset.RunnerScaleSet {
	return &scaleset.RunnerScaleSet{
		Name:          name,
		RunnerGroupID: groupID,
		Labels:        []scaleset.Label{{Name: name}},
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	}
}

func drifted(existing, want *scaleset.RunnerScaleSet) bool {
	labelNames := func(s *scaleset.RunnerScaleSet) []string {
		var names []string
		for _, l := range s.Labels {
			names = append(names, l.Name)
		}
		slices.Sort(names)
		return names
	}
	return existing.RunnerSetting != want.RunnerSetting || !slices.Equal(labelNames(existing), labelNames(want))
}

func (g *GitHub) systemInfo(scaleSetID int) scaleset.SystemInfo {
	return scaleset.SystemInfo{System: "myrunner", Version: g.version, ScaleSetID: scaleSetID, Subsystem: "daemon"}
}

func runnerGroupID(ctx context.Context, client *scaleset.Client, name string) (int, error) {
	if name == "" || strings.EqualFold(name, scaleset.DefaultRunnerGroup) {
		return defaultRunnerGroupID, nil
	}
	group, err := client.GetRunnerGroupByName(ctx, name)
	if err != nil {
		return 0, fmt.Errorf("runner group %q: %w", name, err)
	}
	return group.ID, nil
}

type scaleSet struct {
	client *scaleset.Client
	id     int
	owner  string
	runs   workflowRuns
	logger *slog.Logger
}

func (s *scaleSet) Listen(ctx context.Context, maxRunners int, handle func(context.Context, myrunner.Message) error) error {
	session, err := s.client.MessageSessionClient(ctx, s.id, s.owner)
	if err != nil {
		return err
	}
	defer session.Close(context.WithoutCancel(ctx))
	l, err := listener.New(session, listener.Config{
		ScaleSetID: s.id,
		MaxRunners: maxRunners,
		Logger:     quieter(s.logger.WithGroup("listener"), slog.LevelWarn),
	})
	if err != nil {
		return err
	}
	return l.Run(ctx, scaler{jobs: session, handle: handle})
}

func (s *scaleSet) JITConfig(ctx context.Context, runnerName string) (myrunner.JITConfig, error) {
	jit, err := s.client.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: runnerName, WorkFolder: runnerWorkFolder}, s.id)
	if err != nil {
		return myrunner.JITConfig{}, err
	}
	var id int64
	if jit.Runner != nil {
		id = int64(jit.Runner.ID)
	}
	return myrunner.JITConfig{RunnerID: id, Encoded: jit.EncodedJITConfig}, nil
}

func (s *scaleSet) RemoveRunner(ctx context.Context, runnerID int64) error {
	if runnerID == 0 {
		return nil
	}
	return removeRunnerError(s.client.RemoveRunner(ctx, runnerID))
}

func (s *scaleSet) RemoveRunnerByName(ctx context.Context, runnerName string) (bool, error) {
	runner, err := s.client.GetRunnerByName(ctx, runnerName)
	if err != nil || runner == nil {
		return false, err
	}
	if err := s.RemoveRunner(ctx, int64(runner.ID)); err != nil {
		return false, err
	}
	return true, nil
}

func (s *scaleSet) CancelWorkflowRun(ctx context.Context, repository string, runID int64, force bool) error {
	return s.runs.cancel(ctx, repository, runID, force)
}

func (s *scaleSet) JobOnRunner(ctx context.Context, runnerName string) (myrunner.Job, bool, error) {
	return s.runs.jobOnRunner(ctx, runnerName)
}

func removeRunnerError(err error) error {
	switch {
	case err == nil, errors.Is(err, scaleset.RunnerNotFoundError):
		return nil
	case errors.Is(err, scaleset.JobStillRunningError):
		return fmt.Errorf("%w: %w", myrunner.ErrRunnerBusy, err)
	default:
		return err
	}
}

type jobAcquirer interface {
	AcquireJobs(ctx context.Context, requestIDs []int64) ([]int64, error)
}

type scaler struct {
	jobs   jobAcquirer
	handle func(context.Context, myrunner.Message) error
}

func (s scaler) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	if msg != nil && len(msg.JobAvailableMessages) > 0 {
		ids := make([]int64, 0, len(msg.JobAvailableMessages))
		for _, job := range msg.JobAvailableMessages {
			ids = append(ids, job.RunnerRequestID)
		}
		if _, err := s.jobs.AcquireJobs(ctx, ids); err != nil {
			return fmt.Errorf("acquire jobs: %w", err)
		}
	}
	return s.handle(ctx, toMessage(msg))
}

type minLevelHandler struct {
	slog.Handler
	min slog.Level
}

func quieter(log *slog.Logger, min slog.Level) *slog.Logger {
	return slog.New(minLevelHandler{Handler: log.Handler(), min: min})
}

func (h minLevelHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= h.min && h.Handler.Enabled(ctx, level)
}

func (h minLevelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return minLevelHandler{Handler: h.Handler.WithAttrs(attrs), min: h.min}
}

func (h minLevelHandler) WithGroup(name string) slog.Handler {
	return minLevelHandler{Handler: h.Handler.WithGroup(name), min: h.min}
}

func toMessage(msg *scaleset.RunnerScaleSetMessage) myrunner.Message {
	if msg == nil {
		return myrunner.Message{}
	}
	var out myrunner.Message
	if msg.Statistics != nil {
		out.Statistics = &myrunner.Statistics{TotalAssignedJobs: msg.Statistics.TotalAssignedJobs}
	}
	for _, m := range msg.JobAssignedMessages {
		out.Assigned = append(out.Assigned, job(m.JobMessageBase, "", ""))
	}
	for _, m := range msg.JobStartedMessages {
		out.Started = append(out.Started, job(m.JobMessageBase, m.RunnerName, ""))
	}
	for _, m := range msg.JobCompletedMessages {
		out.Completed = append(out.Completed, job(m.JobMessageBase, m.RunnerName, m.Result))
	}
	return out
}

func job(base scaleset.JobMessageBase, runnerName, result string) myrunner.Job {
	return myrunner.Job{
		ID:            base.JobID,
		Repository:    base.OwnerName + "/" + base.RepositoryName,
		WorkflowRef:   base.JobWorkflowRef,
		WorkflowRunID: base.WorkflowRunID,
		EventName:     base.EventName,
		RunnerName:    runnerName,
		Result:        result,
		QueueTime:     base.QueueTime,
		AssignTime:    base.RunnerAssignTime,
		FinishTime:    base.FinishTime,
	}
}

package githubscaleset

import (
	"context"
	"fmt"
	"log/slog"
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
	existing, err := client.GetRunnerScaleSet(ctx, groupID, cfg.Name)
	if err != nil {
		return nil, fmt.Errorf("scale set %s: look up: %w", cfg.Name, err)
	}
	if existing == nil {
		existing, err = client.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
			Name:          cfg.Name,
			RunnerGroupID: groupID,
			Labels:        []scaleset.Label{{Name: cfg.Name}},
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		if err != nil {
			return nil, fmt.Errorf("scale set %s: create: %w", cfg.Name, err)
		}
		g.logger.Info("scale set created on GitHub", "scale_set", cfg.Name, "scale_set_id", existing.ID)
	}
	client.SetSystemInfo(g.systemInfo(existing.ID))
	return &scaleSet{client: client, id: existing.ID, owner: g.owner, logger: g.logger.With("scale_set", cfg.Name)}, nil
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
	logger *slog.Logger
}

func (s *scaleSet) Listen(ctx context.Context, maxRunners int, handle func(context.Context, myrunner.Message) error) error {
	session, err := s.client.MessageSessionClient(ctx, s.id, s.owner)
	if err != nil {
		return err
	}
	defer session.Close(context.WithoutCancel(ctx))
	l, err := listener.New(session, listener.Config{ScaleSetID: s.id, MaxRunners: maxRunners, Logger: s.logger.WithGroup("listener")})
	if err != nil {
		return err
	}
	return l.Run(ctx, scalerFunc(func(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
		if msg != nil && len(msg.JobAvailableMessages) > 0 {
			ids := make([]int64, 0, len(msg.JobAvailableMessages))
			for _, job := range msg.JobAvailableMessages {
				ids = append(ids, job.RunnerRequestID)
			}
			if _, err := session.AcquireJobs(ctx, ids); err != nil {
				return fmt.Errorf("acquire jobs: %w", err)
			}
		}
		return handle(ctx, ToMessage(msg))
	}))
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
	return s.client.RemoveRunner(ctx, runnerID)
}

type scalerFunc func(context.Context, *scaleset.RunnerScaleSetMessage) error

func (f scalerFunc) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	return f(ctx, msg)
}

func ToMessage(msg *scaleset.RunnerScaleSetMessage) myrunner.Message {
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

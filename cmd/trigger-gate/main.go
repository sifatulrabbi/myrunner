package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/triggergate"
)

const (
	stopRunnerFlag = "stop-runner-on-refusal"
	runnerWorker   = "Runner.Worker"
	refusalFile    = "/run/myrunner/trigger-refused"
	logStreamDelay = time.Second
)

var stopRunnerOnRefusal = slices.ContainsFunc(os.Args[1:], func(arg string) bool {
	return arg == "-"+stopRunnerFlag || arg == "--"+stopRunnerFlag
})

func main() {
	defer func() {
		if r := recover(); r != nil {
			refuse(fmt.Errorf("refused: the gate failed: %v", r))
		}
	}()
	flags := flag.NewFlagSet("trigger-gate", flag.ContinueOnError)
	privateReposOnly := flags.Bool("private-repos-only", false, "also refuse every Job from a public repository")
	flags.Bool(stopRunnerFlag, false, "on a refusal, also SIGKILL the Runner.Worker ancestor so no later step runs (the job-started hook wrappers pass it)")
	if err := flags.Parse(os.Args[1:]); err != nil {
		refuse(fmt.Errorf("refused: %w", err))
	}
	eventName := os.Getenv("GITHUB_EVENT_NAME")
	payload, err := os.ReadFile(os.Getenv("GITHUB_EVENT_PATH"))
	if err != nil {
		refuse(fmt.Errorf("refused %s: the event payload is unreadable: %w", eventName, err))
	}
	if err := triggergate.Check(eventName, payload, triggergate.Policy{PrivateReposOnly: *privateReposOnly}); err != nil {
		refuse(err)
	}
	fmt.Printf("Trusted trigger gate: %s allowed\n", eventName)
}

// The runner runs the job-started hook as a step that only fails itself; later always() steps and action pre: scripts still run: https://github.com/actions/runner/blob/v2.338.2/src/Runner.Worker/JobExtension.cs#L303-L312
func refuse(err error) {
	fmt.Printf("::error title=Trusted trigger gate::%s\n", workflowCommandEscaper.Replace(err.Error()))
	if !stopRunnerOnRefusal {
		os.Exit(1)
	}
	os.WriteFile(refusalFile, []byte(err.Error()+"\n"), 0o644)
	worker, found, lookupErr := runnerWorkerAncestor()
	switch {
	case lookupErr != nil:
		syscall.Kill(os.Getppid(), syscall.SIGKILL)
	case found:
		time.Sleep(logStreamDelay)
		syscall.Kill(worker, syscall.SIGKILL)
	}
	os.Exit(1)
}

func runnerWorkerAncestor() (int, bool, error) {
	for pid := os.Getppid(); pid > 1; {
		out, err := exec.Command("ps", "-o", "ppid=", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
		if err != nil {
			return 0, false, err
		}
		fields := strings.Fields(string(out))
		if len(fields) < 2 {
			return 0, false, errors.New("ps printed no parent and name")
		}
		if filepath.Base(strings.Join(fields[1:], " ")) == runnerWorker {
			return pid, true, nil
		}
		if pid, err = strconv.Atoi(fields[0]); err != nil {
			return 0, false, err
		}
	}
	return 0, false, nil
}

var workflowCommandEscaper = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")

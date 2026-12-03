package triggergate

import (
	"encoding/json"
	"errors"
	"fmt"
)

const (
	trustedBranch    = "main"
	trustedBranchRef = "refs/heads/" + trustedBranch
)

type Policy struct {
	PrivateReposOnly bool
}

type repository struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
	Private  bool   `json:"private"`
}

type event struct {
	Ref         string     `json:"ref"`
	Repository  repository `json:"repository"`
	PullRequest struct {
		Head struct {
			Repo *repository `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref  string      `json:"ref"`
			Repo *repository `json:"repo"`
		} `json:"base"`
	} `json:"pull_request"`
}

func Check(eventName string, payload []byte, policy Policy) error {
	if eventName == "" {
		return errors.New("refused: the runner gave no event name")
	}
	var ev event
	if err := json.Unmarshal(payload, &ev); err != nil {
		return fmt.Errorf("refused %s: unreadable event payload: %w", eventName, err)
	}
	if err := checkTrigger(eventName, ev); err != nil {
		return err
	}
	if policy.PrivateReposOnly && !ev.Repository.Private {
		return fmt.Errorf("refused %s: %s is public, and this Scale set runs Jobs only for private repositories", eventName, ev.Repository.FullName)
	}
	return nil
}

func checkTrigger(eventName string, ev event) error {
	switch eventName {
	case "push":
		if ev.Ref != trustedBranchRef {
			return fmt.Errorf("refused push to %s: only a push to %s is a Trusted trigger", orUnknown(ev.Ref), trustedBranch)
		}
	case "workflow_dispatch":
		if ev.Ref != trustedBranchRef {
			return fmt.Errorf("refused workflow_dispatch on %s: only a workflow_dispatch on %s is a Trusted trigger", orUnknown(ev.Ref), trustedBranch)
		}
	case "pull_request":
		return checkPullRequest(ev)
	case "pull_request_target":
		return errors.New("refused pull_request_target: it runs with the base repository's secrets for code anyone can propose, so it is never a Trusted trigger")
	default:
		return fmt.Errorf("refused %s: the Trusted triggers are a pull_request into %s from a branch of the same repository, a push to %s, and a workflow_dispatch on %s", eventName, trustedBranch, trustedBranch, trustedBranch)
	}
	return nil
}

func checkPullRequest(ev event) error {
	head, base := ev.PullRequest.Head.Repo, ev.PullRequest.Base.Repo
	switch {
	case head == nil || base == nil || head.ID == 0:
		return errors.New("refused pull_request: its head repository is unknown or deleted, so it cannot be shown to come from this repository")
	case head.ID != base.ID:
		return fmt.Errorf("refused pull_request from the fork %s: only a pull request from a branch of %s is a Trusted trigger", head.FullName, base.FullName)
	case ev.PullRequest.Base.Ref != trustedBranch:
		return fmt.Errorf("refused pull_request into %s: only a pull request into %s is a Trusted trigger", orUnknown(ev.PullRequest.Base.Ref), trustedBranch)
	}
	return nil
}

func orUnknown(ref string) string {
	if ref == "" {
		return "an unknown ref"
	}
	return ref
}

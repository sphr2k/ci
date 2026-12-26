package gitops

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/go-github/v94/github"
)

// job is the name of the rollout in deploy.yml. GitHub puts the names of the calling jobs in front.
const job = "gitops"

// LastRollout returns an error unless the newest finished rollout on main became healthy. It looks at the job of the
// rollout, not at its run: starting the update run afterwards can fail without making the rollout unhealthy, and cannot
// make a failed one healthy.
//
// Rollouts that are still running or never started say nothing yet, so the one before them counts. A repository without any
// rollout has none that failed.
func LastRollout(ctx context.Context, api *github.Client, repository, workflow string) error {
	owner, name, _ := strings.Cut(repository, "/")
	runs, _, err := api.Actions.ListWorkflowRunsByFileName(ctx, owner, name, workflow,
		&github.ListWorkflowRunsOptions{Branch: "main", Event: "push", ListOptions: github.ListOptions{PerPage: 20}})
	if err != nil {
		return err
	}
	for _, run := range runs.WorkflowRuns {
		found, _, err := api.Actions.ListWorkflowJobs(ctx, owner, name, run.GetID(), &github.ListWorkflowJobsOptions{Filter: "latest", ListOptions: github.ListOptions{PerPage: 100}})
		if err != nil {
			return err
		}
		at := slices.IndexFunc(found.Jobs, func(item *github.WorkflowJob) bool {
			return item.GetName() == job || strings.HasSuffix(item.GetName(), " / "+job)
		})
		// A newer commit replaces a waiting rollout. GitHub calls that cancelled as well, but the job has no steps.
		if at < 0 || found.Jobs[at].GetStatus() != "completed" || len(found.Jobs[at].Steps) == 0 {
			continue
		}
		if conclusion := found.Jobs[at].GetConclusion(); conclusion != "success" {
			return fmt.Errorf("the last rollout, of %.8s, ended with %s", run.GetHeadSHA(), conclusion)
		}
		return nil
	}
	if len(runs.WorkflowRuns) > 0 {
		return fmt.Errorf("none of the last %d runs on main has finished a rollout", len(runs.WorkflowRuns))
	}
	return nil
}

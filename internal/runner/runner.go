// Package runner switches the runner provider of private repositories without a commit.
//
// Workflows select a runner by size: runs-on: ${{ vars.RUNNER_SMALL || 'ubuntu-24.04' }}. RUNNER_PROVIDER names the
// provider, for steps that only work with one of them. A repository takes part once it has one of these variables.
package runner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/go-github/v94/github"
)

const providerVariable = "RUNNER_PROVIDER"

var sizes = map[string]int{"RUNNER_SMALL": 2, "RUNNER_MEDIUM": 4, "RUNNER_LARGE": 8, "RUNNER_XLARGE": 16}

// labels of a provider, by the number of CPUs.
var labels = map[string]func(cpus int) string{
	"groundbox": func(cpus int) string { return fmt.Sprintf("groundbox-%dvcpu", cpus) },
	"runcloud":  func(cpus int) string { return fmt.Sprintf("runcloud-standard-%d", cpus) },
	"github":    func(int) string { return "ubuntu-24.04" },
}

// Providers lists the names that Use accepts.
func Providers() []string { return slices.Sorted(maps.Keys(labels)) }

func variables(provider string) map[string]string {
	result := map[string]string{providerVariable: provider}
	for name, cpus := range sizes {
		result[name] = labels[provider](cpus)
	}
	return result
}

// Repository is a private repository on GitHub.
type Repository struct {
	API         *github.Client
	Owner, Name string
	// Pause is the time between two looks at a run that is being cancelled. After 30 of them, a person has to look.
	Pause time.Duration
}

func (r Repository) current(ctx context.Context) (map[string]string, error) {
	found, _, err := r.API.Actions.ListRepoVariables(ctx, r.Owner, r.Name, &github.ListOptions{PerPage: 30})
	if err != nil {
		return nil, err
	}
	result := map[string]string{}
	for _, variable := range found.Variables {
		if _, size := sizes[variable.Name]; size || variable.Name == providerVariable {
			result[variable.Name] = variable.Value
		}
	}
	return result, nil
}

// Provider names the provider that has set all the variables. It is empty for a repository that does not take part.
func (r Repository) Provider(ctx context.Context) (string, error) {
	current, err := r.current(ctx)
	if err != nil || len(current) == 0 {
		return "", err
	}
	for _, provider := range Providers() {
		if maps.Equal(current, variables(provider)) {
			return provider, nil
		}
	}
	return "mixed", nil
}

// Use sets the variables.
func (r Repository) Use(ctx context.Context, provider string) error {
	if labels[provider] == nil {
		return fmt.Errorf("unknown provider %q, use one of %s", provider, strings.Join(Providers(), ", "))
	}
	current, err := r.current(ctx)
	if err != nil {
		return err
	}
	want := variables(provider)
	for _, name := range slices.Sorted(maps.Keys(want)) {
		value, exists := current[name]
		switch {
		case !exists:
			_, err = r.API.Actions.CreateRepoVariable(ctx, r.Owner, r.Name, github.ActionsCreateVariableRequest{Name: name, Value: want[name]})
		case value != want[name]:
			_, err = r.API.Actions.UpdateRepoVariable(ctx, r.Owner, r.Name, name, github.ActionsUpdateVariableRequest{Value: new(want[name])})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Waiting is a run with jobs that have no runner yet.
type Waiting struct {
	ID        int64
	Name, URL string
	// Jobs are the waiting ones, with their labels.
	Jobs []string
	// Working says that another job of the run has a runner.
	Working bool
}

// Waiting lists the runs that wait for a runner of another provider. Without a provider, it lists all that wait.
func (r Repository) Waiting(ctx context.Context, provider string) ([]Waiting, error) {
	seen, result := map[int64]bool{}, []Waiting(nil)
	for _, status := range []string{"queued", "in_progress"} {
		options := &github.ListWorkflowRunsOptions{Status: status, ListOptions: github.ListOptions{PerPage: 100}}
		runs, _, err := r.API.Actions.ListRepositoryWorkflowRuns(ctx, r.Owner, r.Name, options)
		if err != nil {
			return nil, err
		}
		for _, run := range runs.WorkflowRuns {
			if seen[run.GetID()] {
				continue
			}
			seen[run.GetID()] = true
			waiting, err := r.waiting(ctx, run, provider)
			if err != nil {
				return nil, err
			}
			if len(waiting.Jobs) > 0 {
				result = append(result, waiting)
			}
		}
	}
	return result, nil
}

func (r Repository) waiting(ctx context.Context, run *github.WorkflowRun, provider string) (Waiting, error) {
	result := Waiting{ID: run.GetID(), Name: run.GetName(), URL: run.GetHTMLURL()}
	var fitting map[string]string
	if provider != "" {
		fitting = variables(provider)
	}
	options := &github.ListWorkflowJobsOptions{Filter: "latest", ListOptions: github.ListOptions{PerPage: 100}}
	for {
		jobs, response, err := r.API.Actions.ListWorkflowJobs(ctx, r.Owner, r.Name, result.ID, options)
		if err != nil {
			return result, err
		}
		for _, job := range jobs.Jobs {
			fits := slices.ContainsFunc(job.Labels, func(label string) bool { return slices.Contains(slices.Collect(maps.Values(fitting)), label) })
			switch {
			case job.GetStatus() == "in_progress":
				result.Working = true
			case job.GetStatus() == "queued" && !fits:
				result.Jobs = append(result.Jobs, job.GetName()+" ("+strings.Join(job.Labels, " ")+")")
			}
		}
		if response.NextPage == 0 {
			return result, nil
		}
		options.Page = response.NextPage
	}
}

// Restart cancels a run that only waits and starts its unfinished jobs again. Finished jobs keep their result: a completed
// apply does not run twice. Cancelling ends the whole run, so one with a working job is left alone.
func (r Repository) Restart(ctx context.Context, run Waiting) error {
	if run.Working {
		return errors.New("left alone, another job is running. Repeat the command when it is done")
	}
	// GitHub accepts a cancellation with 202, which go-github reports as an error.
	if _, err := r.API.Actions.CancelWorkflowRunByID(ctx, r.Owner, r.Name, run.ID); err != nil {
		if _, accepted := errors.AsType[*github.AcceptedError](err); !accepted {
			return fmt.Errorf("could not be cancelled: %w", err)
		}
	}
	for range 30 {
		found, _, err := r.API.Actions.GetWorkflowRunByID(ctx, r.Owner, r.Name, run.ID)
		if err != nil {
			return err
		}
		if found.GetStatus() == "completed" {
			if response, err := r.API.Actions.RerunFailedJobsByID(ctx, r.Owner, r.Name, run.ID); err != nil && (response == nil || response.StatusCode != http.StatusCreated) {
				return fmt.Errorf("cancelled, but could not be restarted: %w", err)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.Pause):
		}
	}
	return errors.New("cancelled, but did not stop in time. Restart it by hand")
}

// Find returns the private repositories of the user, or only the named ones.
func Find(ctx context.Context, api *github.Client, names []string) ([]Repository, error) {
	user, _, err := api.Users.Get(ctx, "")
	if err != nil {
		return nil, err
	}
	var result []Repository
	add := func(found *github.Repository) {
		result = append(result, Repository{API: api, Owner: found.GetOwner().GetLogin(), Name: found.GetName(), Pause: 2 * time.Second})
	}
	for _, name := range names {
		owner, short, full := strings.Cut(name, "/")
		if !full {
			owner, short = user.GetLogin(), name
		}
		found, _, err := api.Repositories.Get(ctx, owner, short)
		if err != nil {
			return nil, err
		}
		if !found.GetPrivate() {
			return nil, fmt.Errorf("%s is public. Its jobs run on GitHub", found.GetFullName())
		}
		add(found)
	}
	if len(names) > 0 {
		return result, nil
	}
	options := &github.RepositoryListByAuthenticatedUserOptions{Visibility: "private", Affiliation: "owner", ListOptions: github.ListOptions{PerPage: 100}}
	for {
		page, response, err := api.Repositories.ListByAuthenticatedUser(ctx, options)
		if err != nil {
			return nil, err
		}
		for _, found := range page {
			if !found.GetArchived() {
				add(found)
			}
		}
		if response.NextPage == 0 {
			return result, nil
		}
		options.Page = response.NextPage
	}
}

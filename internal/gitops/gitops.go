// Package gitops renders a deployment repository with platformctl, publishes the result to its GitOps repository and waits
// until it runs.
//
// platform.yaml names the GitOps repository, and mise.toml pins platformctl. A merge publishes, but only while its commit is
// the newest one on main. If the rollout does not become healthy, the previous state is published again. Main then differs
// from what is published, so updates wait until a person has merged a fix. A rollout ends early if somebody publishes a
// newer state.
package gitops

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/sphr2k/ci/internal/build"
	"github.com/sphr2k/ci/internal/rollout"
)

// Deployment is one deployment repository in its job.
type Deployment struct {
	// Root is the checkout. In a pull request, its first parent is main.
	Root   string
	Commit string
	Run    build.Runner
	// Lease gives a token for the GitOps repository to one piece of work.
	Lease func(ctx context.Context, work func(token string) error) error
	// Mask hides a value from the log.
	Mask func(value string)
	// Tip returns the newest commit on main.
	Tip func(ctx context.Context) (string, error)
	// Healthy fails if the last rollout did not become healthy.
	Healthy func(ctx context.Context) error
	Monitor rollout.Monitor
}

var repositoryURL = regexp.MustCompile(`^https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+\.git$`)

// workspace is a clone of the GitOps repository with the login for it.
type workspace struct {
	d         Deployment
	directory string
	env       []string
}

// open clones the GitOps repository below a directory. The token stays out of the arguments and of the clone.
func (d Deployment) open(ctx context.Context, scratch, token string) (w workspace, err error) {
	text, err := os.ReadFile(filepath.Join(d.Root, "platform.yaml"))
	if err != nil {
		return w, err
	}
	var platform struct {
		Cluster struct {
			GitOps struct {
				Repository string `yaml:"repository"`
				Revision   string `yaml:"revision"`
			} `yaml:"gitops"`
		} `yaml:"cluster"`
	}
	if err := yaml.Unmarshal(text, &platform); err != nil {
		return w, fmt.Errorf("platform.yaml: %w", err)
	}
	settings := platform.Cluster.GitOps
	if !repositoryURL.MatchString(settings.Repository) || settings.Revision == "" || strings.HasPrefix(settings.Revision, "-") {
		return w, errors.New("platform.yaml names no GitOps repository on GitHub with a branch")
	}
	login := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	d.Mask(login)
	w = workspace{d, filepath.Join(scratch, "gitops"), []string{"GIT_CONFIG_COUNT=3", "GIT_CONFIG_KEY_0=http." + settings.Repository + ".extraheader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + login, "GIT_CONFIG_KEY_1=user.name", "GIT_CONFIG_VALUE_1=github-actions[bot]",
		"GIT_CONFIG_KEY_2=user.email", "GIT_CONFIG_VALUE_2=41898282+github-actions[bot]@users.noreply.github.com"}}
	w.env = append(w.env, "GITOPS_REPO="+w.directory)
	_, err = w.run(ctx, d.Root, "git", "clone", "--quiet", "--branch", settings.Revision, settings.Repository, w.directory)
	return w, err
}

func (w workspace) run(ctx context.Context, directory, name string, args ...string) (string, error) {
	output, err := w.d.Run(ctx, build.Command{Directory: directory, Env: w.env, Name: name, Args: args})
	return strings.TrimSpace(string(output)), err
}

func (w workspace) git(ctx context.Context, args ...string) (string, error) {
	return w.run(ctx, w.directory, "git", args...)
}

// newest returns the commit that is published now.
func (w workspace) newest(ctx context.Context) (string, error) {
	branch, err := w.git(ctx, "branch", "--show-current")
	if err != nil {
		return "", err
	}
	found, err := w.git(ctx, "ls-remote", "--exit-code", "origin", "refs/heads/"+branch)
	commit, _, _ := strings.Cut(found, "\t")
	return commit, err
}

// platformctl runs the version that the checkout pins, also for another revision of the repository.
func (w workspace) platformctl(ctx context.Context, root string, args ...string) error {
	_, err := w.run(ctx, w.d.Root, "mise", append(append([]string{"exec", "--", "platformctl"}, args...), "--repo-root", root, "--non-interactive")...)
	return err
}

// inScratch leases the token and runs work in a clone that is removed afterwards.
func (d Deployment) inScratch(ctx context.Context, work func(w workspace, scratch string) error) error {
	scratch, err := os.MkdirTemp("", "gitops-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	return d.Lease(ctx, func(token string) error {
		w, err := d.open(ctx, scratch, token)
		if err != nil {
			return err
		}
		return work(w, scratch)
	})
}

// Plan checks the repository and shows what a merge would change. An update merges on its own. It may do so only while main
// is what is published and the last rollout was healthy.
func (d Deployment) Plan(ctx context.Context, update bool) error {
	return d.inScratch(ctx, func(w workspace, scratch string) error {
		if update {
			if err := d.Healthy(ctx); err != nil {
				return fmt.Errorf("updates wait: %w", err)
			}
			changes, err := w.unpublished(ctx, scratch)
			if err != nil {
				return err
			}
			if changes != "" {
				return fmt.Errorf("updates wait: main is not what is published\n%s", changes)
			}
		}
		if _, err := w.run(ctx, d.Root, "mise", "run", "check"); err != nil {
			return err
		}
		// After the merge it would be too late to notice that nobody can tell when this state is complete.
		if err := w.rendered(ctx, d.Root, filepath.Join(scratch, "rendered-change"), func() error {
			_, err := rollout.Expected(os.DirFS(w.directory))
			return err
		}); err != nil {
			return err
		}
		return w.platformctl(ctx, d.Root, "plan", "apps")
	})
}

// unpublished returns what differs between main and the published state.
func (w workspace) unpublished(ctx context.Context, scratch string) (changes string, err error) {
	main := filepath.Join(scratch, "main")
	if _, err := w.run(ctx, w.d.Root, "git", "worktree", "add", "--quiet", "--detach", main, "HEAD^1"); err != nil {
		return "", err
	}
	err = w.rendered(ctx, main, filepath.Join(scratch, "rendered-main"), func() error {
		changes, err = w.git(ctx, "status", "--porcelain")
		return err
	})
	return changes, err
}

// rendered puts the state of a checkout into the clone for one look at it.
func (w workspace) rendered(ctx context.Context, root, target string, look func() error) error {
	if err := w.platformctl(ctx, root, "export", "manifests", "--to", target); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(w.directory, "rendered")); err != nil {
		return err
	}
	if _, err := w.run(ctx, w.d.Root, "cp", "-R", target+"/.", w.directory); err != nil {
		return err
	}
	if err := look(); err != nil {
		return err
	}
	if _, err := w.git(ctx, "reset", "--quiet", "--hard"); err != nil {
		return err
	}
	_, err := w.git(ctx, "clean", "--quiet", "-ffd")
	return err
}

// Apply publishes the state of the checkout and waits until it is healthy.
func (d Deployment) Apply(ctx context.Context) error {
	var previous, revision string
	var unhealthy error
	if err := d.inScratch(ctx, func(w workspace, _ string) (err error) {
		if previous, err = w.git(ctx, "rev-parse", "HEAD"); err != nil {
			return err
		}
		// Rollouts run one after the other, so no newer one publishes between this check and the push. The push itself fails if
		// somebody else has changed the branch. A rerun of an older commit would publish an older state again.
		tip, err := d.Tip(ctx)
		if err != nil {
			return err
		}
		if tip != d.Commit {
			return fmt.Errorf("%.8s is not the newest commit on main, %.8s is. Nothing was published", d.Commit, tip)
		}
		applied := w.platformctl(ctx, d.Root, "apply", "apps", "--yes")
		// It can have published before it failed or was cancelled.
		if revision, err = w.git(context.WithoutCancel(ctx), "rev-parse", "HEAD"); err != nil || applied != nil {
			return errors.Join(applied, err)
		}
		expected, err := rollout.Expected(os.DirFS(w.directory))
		if err != nil {
			return err
		}
		unhealthy = d.Monitor.Wait(ctx, expected, revision, func(ctx context.Context) (string, error) {
			newest, err := w.newest(ctx)
			if newest == previous {
				newest = revision // GitHub can show a push late.
			}
			return newest, err
		})
		return nil
	}); err != nil {
		if revision == "" || revision == previous {
			return err
		}
		return d.failed(ctx, previous, revision, err)
	}
	if unhealthy != nil {
		return d.failed(ctx, previous, revision, unhealthy)
	}
	return nil
}

func (d Deployment) failed(ctx context.Context, previous, revision string, cause error) error {
	// A cancelled run still has to go back.
	back, err := d.goBack(context.WithoutCancel(ctx), previous, revision)
	if err != nil {
		back = fmt.Sprintf("The previous state could not be published again: %v.", err)
	}
	return fmt.Errorf("the rollout of %.8s failed: %w. %s Updates wait until a rollout succeeds", revision, cause, back)
}

// goBack publishes the previous state as a new commit and says what happened. A newer state of somebody else stays.
func (d Deployment) goBack(ctx context.Context, previous, revision string) (message string, err error) {
	if previous == revision {
		return "It has changed nothing, so there is nothing to go back to.", nil
	}
	err = d.inScratch(ctx, func(w workspace, _ string) error {
		current, err := w.git(ctx, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if current == previous {
			message = "Nothing was published."
			return nil
		}
		if current != revision {
			message = "Somebody has published a newer state, which stays."
			return nil
		}
		commit, err := w.git(ctx, "commit-tree", previous+"^{tree}", "-p", revision, "-m", fmt.Sprintf("rollback: %.8s did not become healthy", revision))
		if err != nil {
			return err
		}
		branch, err := w.git(ctx, "branch", "--show-current")
		if err != nil {
			return err
		}
		if _, err := w.git(ctx, "push", "--quiet", "origin", commit+":refs/heads/"+branch); err != nil {
			return err
		}
		message = fmt.Sprintf("The state of %.8s is published again as %.8s.", previous, commit)
		return nil
	})
	return message, err
}

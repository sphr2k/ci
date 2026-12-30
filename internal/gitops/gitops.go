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
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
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

// The author of what this package and platformctl commit.
const (
	authorName  = "github-actions[bot]"
	authorEmail = "41898282+github-actions[bot]@users.noreply.github.com"
)

// workspace is a clone of the GitOps repository with the login for it. Platformctl works in the same clone and gets the
// login from the environment.
type workspace struct {
	d         Deployment
	directory string
	env       []string
	clone     *git.Repository
	login     *http.BasicAuth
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
	w = workspace{d: d, directory: filepath.Join(scratch, "gitops"), login: &http.BasicAuth{Username: "x-access-token", Password: token}}
	login := base64.StdEncoding.EncodeToString([]byte(w.login.Username + ":" + w.login.Password))
	d.Mask(login)
	w.env = []string{"GIT_CONFIG_COUNT=3", "GIT_CONFIG_KEY_0=http." + settings.Repository + ".extraheader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + login, "GIT_CONFIG_KEY_1=user.name", "GIT_CONFIG_VALUE_1=" + authorName,
		"GIT_CONFIG_KEY_2=user.email", "GIT_CONFIG_VALUE_2=" + authorEmail, "GITOPS_REPO=" + w.directory}
	if w.clone, err = git.PlainCloneContext(ctx, w.directory, false, &git.CloneOptions{URL: settings.Repository, Auth: w.login,
		ReferenceName: plumbing.NewBranchReferenceName(settings.Revision)}); err != nil {
		return w, fmt.Errorf("clone the GitOps repository: %w", err)
	}
	return w, nil
}

func (w workspace) run(ctx context.Context, directory, name string, args ...string) error {
	_, err := w.d.Run(ctx, build.Command{Directory: directory, Env: w.env, Name: name, Args: args})
	return err
}

// head returns the commit that is checked out.
func (w workspace) head() (string, error) {
	head, err := w.clone.Head()
	if err != nil {
		return "", err
	}
	return head.Hash().String(), nil
}

// newest returns the commit that is published now.
func (w workspace) newest(ctx context.Context) (string, error) {
	head, err := w.clone.Head()
	if err != nil {
		return "", err
	}
	origin, err := w.clone.Remote(git.DefaultRemoteName)
	if err != nil {
		return "", err
	}
	published, err := origin.ListContext(ctx, &git.ListOptions{Auth: w.login})
	if err != nil {
		return "", err
	}
	for _, reference := range published {
		if reference.Name() == head.Name() {
			return reference.Hash().String(), nil
		}
	}
	return "", fmt.Errorf("the GitOps repository has no %s", head.Name())
}

// platformctl runs the version that the checkout pins, also for another revision of the repository.
//
// Checked: the Go module of platformctl. Its commands are in internal packages, and each deployment repository pins its own
// version. Mise, which selects that version and runs the checks of the repository, is written in Rust and has no Go API.
func (w workspace) platformctl(ctx context.Context, root string, args ...string) error {
	return w.run(ctx, w.d.Root, "mise", append(append([]string{"exec", "--", "platformctl"}, args...), "--repo-root", root, "--non-interactive")...)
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
		if err := w.run(ctx, d.Root, "mise", "run", "check"); err != nil {
			return err
		}
		// After the merge it would be too late to notice that nobody can tell when this state is complete.
		if err := w.rendered(ctx, d.Root, filepath.Join(scratch, "change"), func(directory string) error {
			_, err := rollout.Expected(os.DirFS(directory))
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
	// Checked: go-git v5. It opens a linked worktree but cannot add one. Its clone of a local directory starts git as well.
	if err := w.run(ctx, w.d.Root, "git", "worktree", "add", "--quiet", "--detach", main, "HEAD^1"); err != nil {
		return "", err
	}
	err = w.rendered(ctx, main, filepath.Join(scratch, "unpublished"), func(directory string) error {
		clone, err := git.PlainOpen(directory)
		if err != nil {
			return err
		}
		tree, err := clone.Worktree()
		if err != nil {
			return err
		}
		status, err := tree.Status()
		if err != nil {
			return err
		}
		// go-git returns the files in random order.
		lines := strings.Split(strings.Trim(status.String(), "\n"), "\n")
		slices.Sort(lines)
		changes = strings.TrimSpace(strings.Join(lines, "\n"))
		return nil
	})
	return changes, err
}

// rendered shows look a copy of the clone with the state of a checkout. The clone stays as it is published.
func (w workspace) rendered(ctx context.Context, root, scratch string, look func(directory string) error) error {
	if err := os.Mkdir(scratch, 0o700); err != nil {
		return err
	}
	state, directory := filepath.Join(scratch, "state"), filepath.Join(scratch, "clone")
	if err := w.platformctl(ctx, root, "export", "manifests", "--to", state); err != nil {
		return err
	}
	if err := errors.Join(os.CopyFS(directory, os.DirFS(w.directory)), os.RemoveAll(filepath.Join(directory, "rendered"))); err != nil {
		return err
	}
	if err := overlay(directory, os.DirFS(state)); err != nil {
		return err
	}
	return look(directory)
}

// overlay copies files over a directory and replaces those that exist. CopyFS alone refuses them.
func overlay(directory string, files fs.FS) error {
	if err := fs.WalkDir(files, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if err := os.Remove(filepath.Join(directory, path)); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	return os.CopyFS(directory, files)
}

// Apply publishes the state of the checkout and waits until it is healthy.
func (d Deployment) Apply(ctx context.Context) error {
	var previous, revision string
	var unhealthy error
	if err := d.inScratch(ctx, func(w workspace, _ string) (err error) {
		if previous, err = w.head(); err != nil {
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
		if revision, err = w.head(); err != nil || applied != nil {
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
		current, err := w.head()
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
		commit, err := w.publish(ctx, previous, revision, fmt.Sprintf("rollback: %.8s did not become healthy", revision))
		if err != nil {
			return err
		}
		message = fmt.Sprintf("The state of %.8s is published again as %.8s.", previous, commit)
		return nil
	})
	return message, err
}

// publish pushes a commit with the files of another one. The push fails if the branch is not at the parent anymore.
func (w workspace) publish(ctx context.Context, state, parent, message string) (string, error) {
	from, err := w.clone.CommitObject(plumbing.NewHash(state))
	if err != nil {
		return "", err
	}
	head, err := w.clone.Head()
	if err != nil {
		return "", err
	}
	author := object.Signature{Name: authorName, Email: authorEmail, When: time.Now()}
	commit, encoded := object.Commit{Author: author, Committer: author, Message: message + "\n", TreeHash: from.TreeHash,
		ParentHashes: []plumbing.Hash{plumbing.NewHash(parent)}}, w.clone.Storer.NewEncodedObject()
	if err := commit.Encode(encoded); err != nil {
		return "", err
	}
	hash, err := w.clone.Storer.SetEncodedObject(encoded)
	if err != nil {
		return "", err
	}
	return hash.String(), w.clone.PushContext(ctx, &git.PushOptions{Auth: w.login,
		RefSpecs: []config.RefSpec{config.RefSpec(hash.String() + ":" + head.Name().String())}})
}

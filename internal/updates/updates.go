// Package updates runs Renovate for the repositories that Forge grants, and starts that run from other repositories.
//
// It works in the checkout of sphr2k/ci. A pull request that is opened with a job's own token would start no checks, so
// Renovate gets one of Forge. Private and public repositories have runs of their own. The deployments are private and
// wait for releases, so theirs is started often. Only the other one may keep what Renovate has looked up: a fork of
// sphr2k/ci can read its cache.
package updates

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/go-github/v94/github"

	"github.com/sphr2k/ci/internal/forge"
)

const (
	renovate       = "ghcr.io/renovatebot/renovate:45.49.6@sha256:912af70bc66d1204339576df0100dede11b13dad290f748544c4f2afd23697b6"
	renovateConfig = ".github/renovate/config.json"
)

// Branch is the prefix of Renovate's branches. Its pull requests merge on their own.
const Branch = "renovate/"

// Private updates the private repositories.
func Private(ctx context.Context, client *forge.Client, stdout, stderr io.Writer) error {
	return run(ctx, client, true, "", stdout, stderr)
}

// Public updates the public repositories and keeps what Renovate has looked up in a directory.
func Public(ctx context.Context, client *forge.Client, cache string, stdout, stderr io.Writer) error {
	return run(ctx, client, false, cache, stdout, stderr)
}

func run(ctx context.Context, client *forge.Client, private bool, cache string, stdout, stderr io.Writer) error {
	config, err := filepath.Abs(renovateConfig)
	if err != nil {
		return err
	}
	options := []string{"run", "--rm", "--env", "RENOVATE_TOKEN", "--env", "RENOVATE_REPOSITORIES", "--env", "RENOVATE_CONFIG_FILE=/config.json",
		"--volume", config + ":/config.json:ro"}
	if !private {
		cache, err := filepath.Abs(cache)
		if err != nil {
			return err
		}
		if err := shareCache(cache); err != nil {
			return err
		}
		// The tools that Renovate installs stay out of it.
		options = append(options, "--env", "RENOVATE_CACHE_DIR=/cache", "--env", "RENOVATE_CONTAINERBASE_DIR=/tmp/renovate/containerbase", "--volume", cache+":/cache")
	}
	ctx, cancel := context.WithTimeout(ctx, 55*time.Minute)
	defer cancel()
	lease := forge.Selection{}
	if private {
		// Docker Hardened Images need a login even to list their tags. Only sphr2k/homelab uses them.
		lease.Secrets = []string{"DOCKER_HUB_TOKEN", "DOCKER_HUB_USERNAME"}
		options = append(options, "--env", "RENOVATE_HOST_RULES", "--env", "RENOVATE_SECRETS",
			"--env", `RENOVATE_CUSTOM_ENV_VARIABLES={"VENDIR_GITHUB_API_TOKEN":"{{ secrets.GITHUB_API_TOKEN }}"}`)
	}
	return client.With(ctx, lease, func(values map[string]string) error {
		repositories, err := granted(ctx, values["GH_TOKEN"], client.Transport, private)
		if err != nil {
			return err
		}
		if len(repositories) == 0 {
			return fmt.Errorf("no %s repository granted by Forge", map[bool]string{true: "private", false: "public"}[private])
		}
		// Checked: github.com/moby/moby/client. It has no counterpart of `docker run`, which pulls, starts, streams, waits, passes on
		// signals and removes, and it does not read the context of a workstation, only DOCKER_HOST.
		command := exec.CommandContext(ctx, "docker", append(options, renovate)...)
		command.Env = append(os.Environ(), "RENOVATE_TOKEN="+values["GH_TOKEN"], "RENOVATE_REPOSITORIES="+strings.Join(repositories, ","))
		if private {
			rules, err := json.Marshal([]map[string]string{{"hostType": "docker", "matchHost": "dhi.io",
				"username": values["DOCKER_HUB_USERNAME"], "password": values["DOCKER_HUB_TOKEN"]}})
			if err != nil {
				return err
			}
			command.Env = append(command.Env, "RENOVATE_HOST_RULES="+string(rules))
			// Renovate starts vendir without a token for the API, and the address of a runner has often used up its anonymous requests.
			// As a secret, it is hidden in the public log.
			secrets, err := json.Marshal(map[string]string{"GITHUB_API_TOKEN": values["GH_TOKEN"]})
			if err != nil {
				return err
			}
			command.Env = append(command.Env, "RENOVATE_SECRETS="+string(secrets))
		}
		command.Stdout, command.Stderr = stdout, stderr
		if err := command.Run(); err != nil {
			return fmt.Errorf("a repository was skipped by Renovate, see its result in the log: %w", err)
		}
		return nil
	})
}

// granted returns the repositories that the token reaches.
func granted(ctx context.Context, token string, transport http.RoundTripper, private bool) ([]string, error) {
	if transport == nil {
		transport = http.DefaultTransport
	}
	api, err := github.NewClient(github.WithTransport(transport), github.WithAuthToken(token))
	if err != nil {
		return nil, err
	}
	var result []string
	for page := 1; page != 0; {
		list, response, err := api.Apps.ListRepos(ctx, &github.ListOptions{Page: page, PerPage: 100})
		if err != nil {
			return nil, err
		}
		for _, repository := range list.Repositories {
			if repository.GetPrivate() == private {
				result = append(result, repository.GetFullName())
			}
		}
		page = response.NextPage
	}
	return result, nil
}

// shareCache lets the user of the container write to a cache that the runner has restored.
func shareCache(directory string) error {
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return err
	}
	return filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.Chmod(path, 0o777)
		}
		return os.Chmod(path, 0o666)
	})
}

const dispatch = "https://api.github.com/repos/sphr2k/ci/actions/workflows/updates.yml/dispatches"

// Announce starts the update run after a release or a rollout. It is a job of its own: if it fails, the release and the
// rollout stay as they are, the job can be repeated alone, and the hourly run finds the update as well.
func Announce(ctx context.Context, client *forge.Client) error {
	return client.With(ctx, forge.Selection{Types: []string{forge.GitHub}}, func(values map[string]string) error {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, dispatch, bytes.NewReader([]byte(`{"ref":"main"}`)))
		if err != nil {
			return err
		}
		request.Header.Set("Authorization", "Bearer "+values["GH_TOKEN"])
		request.Header.Set("Accept", "application/vnd.github+json")
		response, err := (&http.Client{Transport: client.Transport}).Do(request)
		if err != nil {
			return errors.New("the update run was not started: no connection to GitHub")
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode < 200 || response.StatusCode > 299 {
			return fmt.Errorf("the update run was not started: HTTP %d", response.StatusCode)
		}
		return nil
	})
}

// Start starts the update run for all repositories, from a job of sphr2k/ci itself. Its own token may do that with
// actions: write, so it needs none of Forge.
func Start(ctx context.Context, client *github.Client) error {
	_, _, err := client.Actions.CreateWorkflowDispatchEventByFileName(ctx, "sphr2k", "ci", "updates.yml",
		github.CreateWorkflowDispatchEventRequest{Ref: "main", Inputs: map[string]any{"all": "true"}})
	if err != nil {
		return fmt.Errorf("the update run was not started: %w", err)
	}
	return nil
}

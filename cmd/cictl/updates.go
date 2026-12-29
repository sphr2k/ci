package main

import (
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

// runUpdates runs in the checkout of sphr2k/ci. A pull request that is opened with a job's own token would start no checks.
//
// Private and public repositories have runs of their own. The deployments are private and wait for releases, so theirs is
// started often. Only the other one may keep what Renovate has looked up: a fork of sphr2k/ci can read its cache.
func runUpdates(ctx context.Context, args []string, client *forge.Client, transport http.RoundTripper, stdout, stderr io.Writer) error {
	private := len(args) == 1 && args[0] == "private"
	if !private && (len(args) != 2 || args[0] != "public" || args[1] == "") {
		return errors.New("usage: cictl updates private | cictl updates public CACHE")
	}
	config, err := filepath.Abs(renovateConfig)
	if err != nil {
		return err
	}
	options := []string{"run", "--rm", "--env", "RENOVATE_TOKEN", "--env", "RENOVATE_REPOSITORIES", "--env", "RENOVATE_CONFIG_FILE=/config.json",
		"--volume", config + ":/config.json:ro"}
	if !private {
		cache, err := filepath.Abs(args[1])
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
		repositories, err := granted(ctx, values["GH_TOKEN"], transport, private)
		if err != nil {
			return err
		}
		if len(repositories) == 0 {
			return fmt.Errorf("Forge grants no %s repository", args[0])
		}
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
			return fmt.Errorf("Renovate has skipped a repository, see its result in the log: %w", err)
		}
		return nil
	})
}

// granted returns the repositories that the token reaches.
func granted(ctx context.Context, token string, transport http.RoundTripper, private bool) ([]string, error) {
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

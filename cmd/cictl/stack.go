package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sphr2k/ci/internal/build"
	"github.com/sphr2k/ci/internal/forge"
	"github.com/sphr2k/ci/internal/hub"
	"github.com/sphr2k/ci/internal/record"
	"github.com/sphr2k/ci/internal/source"
	"github.com/sphr2k/ci/internal/stack"
)

// updates is the prefix of Renovate's branches. Its pull requests merge on their own.
const updates = "renovate/"

// runStack works on the checkout of a deployment repository. FORGE_STACK names the stack, except for select.
func runStack(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	usage := errors.New("usage: cictl stack select|mode|setup|review|backup [flags]")
	if len(args) == 0 {
		return usage
	}
	flags := flag.NewFlagSet("stack "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	directory := flags.String("repo", ".", "checkout of the deployment repository")
	apply := flags.Bool("apply", false, "prepare an apply instead of a plan")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	name := getenv("FORGE_STACK")
	root := filepath.Join(*directory, "stacks", name, "tofu")
	if args[0] != "select" && args[0] != "mode" {
		if !filepath.IsLocal(name) || strings.ContainsAny(name, `/\`) || name == "." {
			return fmt.Errorf("invalid FORGE_STACK %q", name)
		}
		if _, err := os.Stat(root); err != nil {
			return err
		}
	}
	switch args[0] {
	case "select":
		return selectStacks(*directory, getenv, stderr)
	case "mode":
		event, err := readDeployment(getenv)
		if err != nil {
			return err
		}
		mode := stack.Mode{Command: "plan", PullRequest: event.PullRequest.Number, Reason: "a pull request shows its plan"}
		if getenv("GITHUB_EVENT_NAME") != "pull_request" {
			api, err := githubClient(getenv)
			if err != nil {
				return err
			}
			_, workflow, _ := strings.Cut(getenv("GITHUB_WORKFLOW_REF"), "/.github/workflows/")
			workflow, _, _ = strings.Cut(workflow, "@")
			if mode, err = stack.Decide(ctx, api, getenv("GITHUB_REPOSITORY"), getenv("GITHUB_SHA"), workflow); err != nil {
				return err
			}
			if mode.Command == "plan" {
				fmt.Fprintf(stderr, "::warning::Nothing is applied: %s.\n", mode.Reason)
			}
		}
		fmt.Fprintf(stderr, "%s: %s\n", mode.Command, mode.Reason)
		return setOutputs(getenv, func(out io.Writer) error {
			pull := ""
			if mode.PullRequest != 0 {
				pull = strconv.Itoa(mode.PullRequest)
			}
			_, err := fmt.Fprintf(out, "command=%s\npr=%s\n", mode.Command, pull)
			return err
		})
	case "setup":
		return setupStack(ctx, *directory, name, *apply, getenv, stdout)
	case "review":
		event, err := readDeployment(getenv)
		if err != nil {
			return err
		}
		plan, err := build.Exec(stderr)(ctx, build.Command{Directory: root, Name: "tofu", Args: []string{"show", "-json", "tfplan"}})
		if err != nil {
			return err
		}
		var labels []string
		for _, label := range event.PullRequest.Labels {
			labels = append(labels, label.Name)
		}
		return stack.Review(plan, labels, strings.HasPrefix(event.PullRequest.Head.Ref, updates))
	case "backup":
		client := forge.FromActions(getenv, stdout)
		read := map[string]string{}
		for _, variable := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"} {
			read[variable] = getenv(variable)
		}
		backup := stack.Backup{Root: root, Stack: name, Wait: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}}
		copied, err := backup.Copy(ctx, read, func(ctx context.Context) (map[string]string, error) {
			return client.Lease(ctx, forge.Selection{Types: []string{forge.CloudflareR2}, R2Prefix: "_backup/" + name + "/"})
		})
		if err != nil {
			return fmt.Errorf("state backup: %w", err)
		}
		fmt.Fprintln(stderr, "State copied to", copied)
		return nil
	}
	return usage
}

// deployment is the part of a GitHub event that a deployment looks at.
type deployment struct {
	PullRequest struct {
		Number int
		Head   struct{ Ref string }
		Labels []struct{ Name string }
	} `json:"pull_request"`
}

func readDeployment(getenv func(string) string) (event deployment, err error) {
	text, err := os.ReadFile(getenv("GITHUB_EVENT_PATH"))
	if err != nil {
		return event, err
	}
	return event, json.Unmarshal(text, &event)
}

// selectStacks compares a commit with its first parent. In a pull request that is main, on main the state before the
// merge.
func selectStacks(directory string, getenv func(string) string, stderr io.Writer) error {
	commit := getenv("GITHUB_SHA")
	repository, err := source.Open(directory)
	if err != nil {
		return err
	}
	base, err := repository.Parent(commit)
	if err != nil {
		return err
	}
	selection, err := stack.Select(repository, base, commit)
	if err != nil {
		return err
	}
	for _, name := range selection.Removed {
		fmt.Fprintf(stderr, "::warning::The stack %s was removed. Its resources still exist: nothing destroys them.\n", name)
	}
	_, gitops, err := repository.Read(commit, "platform.yaml")
	if err != nil {
		return err
	}
	stacks, err := json.Marshal(selection.Stacks)
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "stacks: %s\nGitOps: %t\n", strings.Join(selection.Stacks, ", "), gitops)
	return setOutputs(getenv, func(out io.Writer) error {
		_, err := fmt.Fprintf(out, "stacks=%s\ngitops=%t\n", stacks, gitops)
		return err
	})
}

// setupStack completes the OpenTofu root and exports variables to the later steps. A plan also checks the pinned release. An
// apply uses the saved plan, which contains its references.
func setupStack(ctx context.Context, directory, name string, apply bool, getenv func(string) string, stdout io.Writer) error {
	root := os.DirFS(directory)
	own := os.DirFS(filepath.Join(directory, "stacks", name))
	config, err := stack.ReadConfig(own)
	if err != nil {
		return err
	}
	shared, err := filepath.Glob(filepath.Join(directory, "stacks", "*.tf"))
	if err != nil {
		return err
	}
	for _, file := range shared {
		text, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(directory, "stacks", name, "tofu", filepath.Base(file)), text, 0o644); err != nil {
			return err
		}
	}
	values := map[string]string{"TF_CLI_ARGS_init": "-backend-config=key=" + name + "/terraform.tfstate"}
	if config.CLIConfig != "" {
		if values["TF_CLI_CONFIG_FILE"], err = filepath.Abs(filepath.Join(directory, config.CLIConfig)); err != nil {
			return err
		}
	}
	if !apply {
		a, err := open(ctx, getenv)
		if err != nil {
			return err
		}
		defer a.close()
		references, err := stack.Pinned(ctx, records{a}, root, name)
		if err != nil {
			return err
		}
		if references != nil {
			text, err := json.Marshal(references)
			if err != nil {
				return err
			}
			values["TF_VAR_worker_references"] = string(text)
		}
	}
	if config.Setup != nil {
		resolved, err := config.Setup.Resolve(ctx, forge.FromActions(getenv, stdout), own, apply, getenv("GH_TOKEN"))
		if err != nil {
			return err
		}
		for _, variable := range slices.Sorted(maps.Keys(resolved)) {
			if _, exists := values[variable]; exists {
				return fmt.Errorf("the setup sets %s, which belongs to CI", variable)
			}
			values[variable] = resolved[variable]
		}
	}
	return forge.Export(getenv("GITHUB_ENV"), values)
}

// records reads releases of every repository.
type records struct{ access }

func (r records) PullRecord(ctx context.Context, repository, digest string) ([]byte, error) {
	return r.registry.PullRecord(ctx, repository, digest)
}

func (r records) VerifyRecord(ctx context.Context, release record.Release, digest string) error {
	return r.checker.VerifyRecord(ctx, release, digest)
}

func (r records) OnMain(ctx context.Context, repository, commit, oldest string) (bool, error) {
	history, err := hub.New(r.github, repository)
	if err != nil {
		return false, err
	}
	tip, err := history.Main(ctx)
	if err != nil {
		return false, err
	}
	if commit != tip {
		if before, err := history.Ancestor(ctx, commit, tip); err != nil || !before {
			return false, err
		}
	}
	if oldest == "" || oldest == commit {
		return true, nil
	}
	return history.Ancestor(ctx, oldest, commit)
}

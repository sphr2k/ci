// Command cictl makes the delivery decisions of sphr2k/ci, in a workflow and on a workstation.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"time"

	"github.com/google/go-github/v94/github"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/sphr2k/ci/internal/forge"
	"github.com/sphr2k/ci/internal/inventory"
	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/registry"
	"github.com/sphr2k/ci/internal/source"
	"github.com/sphr2k/ci/internal/updates"
	"github.com/sphr2k/ci/internal/version"
)

const usage = `usage: cictl COMMAND

  title      check the pull request title in PR_TITLE
  inventory  print main and the releases of GITHUB_REPOSITORY as JSON, read with GH_TOKEN. With --repo also what the data
             that a push releases was last built from
  forge      lease the credentials of this job, for the command in FORGE_RUN or for its later steps. FORGE_RUN is a program and
             its arguments, separated by spaces. No shell reads it. "forge revoke" ends the Cloudflare API token that later
             steps got
  plan       print what a run checks, builds and releases as JSON, and explain it on stderr
  go-cache   name the Go caches of a module as step outputs, for actions/go-cache
  build      build a CLI or an OpenTofu provider into a directory, or a Go image into the registry
  check      apply the changes of an OpenTofu provider to its source and test them, without building it
  smoke      start what was built, on this machine
  publish    store a built CLI or provider in the registry, without a tag
  images     build the images of a Bake file: load them for the tests, check all platforms, or push them for a release
  container  build the image that belongs to the Workers of a plan, and start it: for the tests, or for a release
  attest     sign the evidence of an artifact that the workflow of this job has built
  receipt    sign or verify that this run has checked a Go module
  self       sign and publish the cictl that this job has built, for the jobs that run from this commit
  stack      select, prepare, review or back up the OpenTofu stacks of a deployment repository
  deploy     bring one released component live, as DEPLOYMENT describes it
  gitops     plan or apply the GitOps state of a deployment repository
  module     release a Go module of sphr2k/ci that others import, if something in it has changed, and start the update run
  announce   start the update run of sphr2k/ci
  updates    run Renovate for the private or the public repositories that Forge grants
  runner     show or switch the runner provider of private repositories
  app        release the macOS app of a plan on GitHub, as a ZIP and its SHA-256
  release    release one product of a plan as this job, or complete its earlier release, and print the result as JSON`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			os.Exit(max(exit.ExitCode(), 1)) // The command has said what is wrong.
		}
		fmt.Fprintln(os.Stderr, "cictl:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch command, args := args[0], args[1:]; command {
	case "title":
		return version.Validate(getenv("PR_TITLE"))
	case "inventory":
		return runInventory(ctx, args, getenv, stdout, stderr)
	case "forge":
		if len(args) == 1 && args[0] == "revoke" {
			forge.FromActions(getenv, stdout).RevokeCloudflare(ctx, getenv("CLOUDFLARE_API_TOKEN"))
			return nil
		}
		return runForge(ctx, forge.FromActions(getenv, stdout), getenv, stdout, stderr)
	case "plan":
		return runPlan(args, getenv, stdout, stderr)
	case "go-cache":
		return runGoCache(ctx, args, getenv, stderr)
	case "build", "check", "smoke", "publish":
		return runArtifact(ctx, command, args, getenv, stdout, stderr)
	case "images":
		return runImages(ctx, args, getenv, stdout, stderr)
	case "stack":
		return runStack(ctx, args, getenv, stdout, stderr)
	case "gitops":
		return runGitOps(ctx, args, getenv, stdout, stderr)
	case "deploy":
		return runDeploy(ctx, args, getenv, stdout)
	case "module":
		return runModule(ctx, args, getenv, stderr)
	case "announce":
		return updates.Announce(ctx, forge.FromActions(getenv, stdout))
	case "updates":
		switch client := forge.FromActions(getenv, stdout); {
		case len(args) == 1 && args[0] == "private":
			return updates.Private(ctx, client, stdout, stderr)
		case len(args) == 2 && args[0] == "public" && args[1] != "":
			return updates.Public(ctx, client, args[1], stdout, stderr)
		}
		return errors.New("usage: cictl updates private | cictl updates public CACHE")
	case "container":
		return runContainer(ctx, args, getenv, stdout, stderr)
	case "attest":
		return runAttest(ctx, args, getenv, stderr)
	case "receipt":
		return runReceipt(ctx, args, getenv, stderr)
	case "self":
		return runSelf(ctx, args, getenv, stderr)
	case "runner":
		return runRunner(ctx, args, getenv, stdout, stderr)
	case "app":
		return runApp(ctx, args, getenv, stderr)
	case "release":
		return runRelease(ctx, args, getenv, stdout, stderr)
	default:
		return errors.New(usage)
	}
}

func githubClient(getenv func(string) string) (*github.Client, error) {
	return github.NewClient(github.WithAuthToken(getenv("GH_TOKEN")))
}

// runForge takes what to lease from the environment.
func runForge(ctx context.Context, client *forge.Client, getenv func(string) string, stdout, stderr io.Writer) error {
	selection := forge.Selection{Types: strings.Fields(getenv("FORGE_TYPES")), R2Prefix: getenv("FORGE_R2_PREFIX"),
		Secrets: strings.Fields(getenv("FORGE_SECRETS"))}
	line := strings.Fields(getenv("FORGE_RUN"))
	if len(line) == 0 {
		values, err := client.Lease(ctx, selection)
		if err != nil {
			return err
		}
		return forge.Export(getenv("GITHUB_ENV"), values)
	}
	return client.With(ctx, selection, func(values map[string]string) error {
		// The caller names the program, so there is no API for it.
		command := exec.CommandContext(ctx, line[0], line[1:]...)
		command.Stdout, command.Stderr, command.Env = stdout, stderr, os.Environ()
		command.Cancel = func() error { return command.Process.Signal(os.Interrupt) }
		command.WaitDelay = 5 * time.Second
		for name, value := range values {
			command.Env = append(command.Env, name+"="+value)
		}
		return command.Run()
	})
}

func runInventory(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("inventory", flag.ContinueOnError)
	flags.SetOutput(stderr)
	directory := flags.String("repo", "", "clone of the repository at GITHUB_SHA")
	if err := flags.Parse(args); err != nil {
		return err
	}
	name := getenv("GITHUB_REPOSITORY")
	client, err := githubClient(getenv)
	if err != nil {
		return err
	}
	result, err := inventory.Collect(ctx, client, name)
	if err != nil {
		return err
	}
	if *directory != "" {
		repository, err := source.Open(*directory)
		if err != nil {
			return err
		}
		products, err := plan.Products(name, getenv("GITHUB_SHA"), repository)
		if err != nil {
			return err
		}
		// GHCR takes the token of a job with any name.
		login := auth.StaticCredential("ghcr.io", auth.Credential{Username: "cictl", Password: getenv("GH_TOKEN")})
		records := registry.Connect(http.DefaultTransport, login, 2*time.Second, 5*time.Second)
		if result.Channels, err = inventory.Channels(ctx, records, name, products); err != nil {
			return err
		}
	}
	return write(stdout, result)
}

func runPlan(args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("plan", flag.ContinueOnError)
	flags.SetOutput(stderr)
	directory := flags.String("repo", ".", "clone of the repository")
	eventFile := flags.String("event-file", "", "recorded event. Default is the event of this GitHub job")
	outputs := flags.Bool("outputs", false, "also write the jobs of the run to GITHUB_OUTPUT")
	inventoryFile := flags.String("inventory", "", "output of cictl inventory. A pull request needs none")
	if err := flags.Parse(args); err != nil {
		return err
	}
	event, err := readEvent(*eventFile, getenv)
	if err != nil {
		return err
	}
	var released *plan.Inventory
	if *inventoryFile != "" {
		if err := read(*inventoryFile, &released); err != nil {
			return err
		}
	}
	repository, err := source.Open(*directory)
	if err != nil {
		return err
	}
	result, err := plan.Evaluate(event, released, repository)
	if err != nil {
		return err
	}
	result.Explain(stderr)
	if err := write(stdout, result); err != nil {
		return err
	}
	if *outputs {
		if err := setOutputs(getenv, result.Outputs); err != nil {
			return err
		}
	}
	return result.Failed()
}

// setOutputs adds the outputs of the running step.
func setOutputs(getenv func(string) string, add func(io.Writer) error) error {
	out, err := os.OpenFile(getenv("GITHUB_OUTPUT"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("GITHUB_OUTPUT: %w", err)
	}
	return errors.Join(add(out), out.Close())
}

// readPlan takes the plan of one product from the variable PLAN, because a job gets it as an input of its workflow.
func readPlan(file string, getenv func(string) string) (planned plan.Plan, err error) {
	if file != "" {
		return planned, read(file, &planned)
	}
	return planned, decode(strings.NewReader(getenv("PLAN")), "PLAN", &planned)
}

func readEvent(file string, getenv func(string) string) (event plan.Event, err error) {
	if file != "" {
		return event, read(file, &event)
	}
	payload, err := os.ReadFile(getenv("GITHUB_EVENT_PATH"))
	if err != nil {
		return event, fmt.Errorf("without --event-file, plan needs the event of a GitHub job: %w", err)
	}
	return plan.EventFromActions(getenv, payload)
}

func read(file string, value any) error {
	input, err := os.Open(file)
	if err != nil {
		return err
	}
	defer func() { _ = input.Close() }()
	return decode(input, file, value)
}

func decode(input io.Reader, name string, value any) error {
	decoder := json.NewDecoder(input)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func write(out io.Writer, value any) error {
	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

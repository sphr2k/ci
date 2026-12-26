// Command cictl makes the delivery decisions of sphr2k/ci, in a workflow and on a workstation.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"

	"github.com/google/go-github/v94/github"

	"github.com/sphr2k/ci/internal/inventory"
	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/source"
	"github.com/sphr2k/ci/internal/version"
)

const usage = `usage: cictl COMMAND

  title      check the pull request title in PR_TITLE
  inventory  print main and the releases of GITHUB_REPOSITORY as JSON, read with GH_TOKEN
  plan       print what a run checks, builds and releases as JSON, and explain it on stderr
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr); err != nil {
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
		client, err := github.NewClient(github.WithAuthToken(getenv("GH_TOKEN")))
		if err != nil {
			return err
		}
		result, err := inventory.Collect(ctx, client, getenv("GITHUB_REPOSITORY"))
		if err != nil {
			return err
		}
		return write(stdout, result)
	case "plan":
		return runPlan(args, getenv, stdout, stderr)
	default:
		return errors.New(usage)
	}
}

func runPlan(args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("plan", flag.ContinueOnError)
	flags.SetOutput(stderr)
	directory := flags.String("repo", ".", "clone of the repository")
	eventFile := flags.String("event-file", "", "recorded event. Default is the event of this GitHub job")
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
	return result.Failed()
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
	defer input.Close()
	decoder := json.NewDecoder(input)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	return nil
}

func write(out io.Writer, value any) error {
	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

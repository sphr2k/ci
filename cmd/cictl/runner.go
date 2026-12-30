package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/sphr2k/ci/internal/runner"
)

// runRunner is for a person on a workstation. Without GH_TOKEN it uses the login of gh.
func runRunner(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	usage := fmt.Errorf("usage: cictl runner status|use [--repo NAME]... [%s]", strings.Join(runner.Providers(), "|"))
	if len(args) == 0 || args[0] != "status" && args[0] != "use" {
		return usage
	}
	flags := flag.NewFlagSet("runner "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	var names []string
	flags.Func("repo", "only this private repository, also one that does not take part yet. Repeatable", func(name string) error {
		names = append(names, name)
		return nil
	})
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	provider := flags.Arg(0)
	if (args[0] == "use") != (flags.NArg() == 1) {
		return usage
	}
	token := getenv("GH_TOKEN")
	if token == "" {
		// Checked: auth.TokenForHost of github.com/cli/go-gh/v2. It cannot read the keyring, where gh keeps a login by default, and
		// starts `gh auth token` for it.
		output, err := exec.CommandContext(ctx, "gh", "auth", "token").Output()
		if err != nil {
			return errors.New("set GH_TOKEN or sign in with gh")
		}
		token = strings.TrimSpace(string(output))
	}
	api, err := githubClient(func(string) string { return token })
	if err != nil {
		return err
	}
	repositories, err := runner.Find(ctx, api, names)
	if err != nil {
		return err
	}
	current := make([]string, len(repositories))
	group, reading := errgroup.WithContext(ctx)
	group.SetLimit(8)
	for at, repository := range repositories {
		group.Go(func() (err error) {
			current[at], err = repository.Provider(reading)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	var failed []error
	for at, repository := range repositories {
		if current[at] == "" && len(names) == 0 {
			continue
		}
		if err := switchRunner(ctx, repository, current[at], provider, stdout); err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", repository.Name, err))
		}
	}
	return errors.Join(failed...)
}

func switchRunner(ctx context.Context, repository runner.Repository, current, provider string, stdout io.Writer) error {
	if provider != "" {
		if err := repository.Use(ctx, provider); err != nil {
			return err
		}
		current = provider
	}
	if current == "" {
		current = "defaults of the workflows"
	}
	_, _ = fmt.Fprintf(stdout, "%s: %s\n", repository.Name, current)
	runs, err := repository.Waiting(ctx, provider)
	if err != nil {
		return err
	}
	for _, run := range runs {
		result := "waiting"
		if provider != "" {
			result = "restarted"
			if err := repository.Restart(ctx, run); err != nil {
				result = err.Error()
			}
		}
		_, _ = fmt.Fprintf(stdout, "  %s: %s: %s\n    %s\n", run.Name, strings.Join(run.Jobs, ", "), result, run.URL)
	}
	return nil
}

package main

import (
	"context"
	"flag"
	"io"

	"github.com/sphr2k/ci/internal/app"
	"github.com/sphr2k/ci/internal/hub"
)

// runApp needs GH_TOKEN with contents: write.
func runApp(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) error {
	flags := flag.NewFlagSet("app", flag.ContinueOnError)
	flags.SetOutput(stderr)
	planFile := flags.String("plan", "", "output of cictl plan. Default is the variable PLAN")
	directory := flags.String("directory", "dist", "directory with the ZIP that the build has made and the smoke test has started")
	if err := flags.Parse(args); err != nil {
		return err
	}
	planned, err := readPlan(*planFile, getenv)
	if err != nil {
		return err
	}
	client, err := githubClient(getenv)
	if err != nil {
		return err
	}
	source, err := hub.New(client, getenv("GITHUB_REPOSITORY"))
	if err != nil {
		return err
	}
	return app.Release(ctx, source, planned, getenv("GITHUB_REPOSITORY"), getenv("GITHUB_SHA"), *directory)
}

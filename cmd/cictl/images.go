package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"runtime"
	"strings"
	"time"

	"github.com/sphr2k/ci/internal/bake"
	"github.com/sphr2k/ci/internal/registry"
)

// runImages takes the version, the source and the Bake file from the job. Only push needs a docker login.
func runImages(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: cictl images load|check|push [--file docker-bake.hcl] [--version dev]")
	}
	flags := flag.NewFlagSet("images", flag.ContinueOnError)
	flags.SetOutput(stderr)
	file := flags.String("file", "docker-bake.hcl", "Bake file")
	version := flags.String("version", "dev", "version to release")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	builder := bake.Builder{File: *file, Version: *version, Repository: getenv("GITHUB_REPOSITORY"), Commit: getenv("GITHUB_SHA"),
		Platform: "linux/" + runtime.GOARCH, Docker: bake.Docker(stderr, *version),
		Wait: []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second}}
	switch args[0] {
	case "load":
		return builder.Load(ctx)
	case "check":
		return builder.Check(ctx)
	case "push":
	default:
		return fmt.Errorf("unknown command images %s", args[0])
	}
	store, err := registry.New()
	if err != nil {
		return err
	}
	builder.Describe = store.Describe
	images, err := builder.Push(ctx)
	if err != nil {
		return err
	}
	// The artifacts of cictl release.
	result := map[string]string{}
	for _, image := range images {
		result[image.Name] = image.Reference
		_, _ = fmt.Fprintf(stderr, "%s has %s. The tests start %s, %s.\n", image.Reference, strings.Join(image.Platforms, ", "), builder.Platform, image.Tested)
	}
	return write(stdout, result)
}

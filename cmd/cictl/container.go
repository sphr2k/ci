package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/sphr2k/ci/internal/bake"
	"github.com/sphr2k/ci/internal/deliver"
	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/record"
	"github.com/sphr2k/ci/internal/registry"
)

// runContainer builds what the plan names. Only push needs a docker login that can write packages.
func runContainer(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: cictl container load|push --plan FILE")
	}
	flags := flag.NewFlagSet("container", flag.ContinueOnError)
	flags.SetOutput(stderr)
	planFile := flags.String("plan", "", "output of cictl plan")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	var planned plan.Plan
	if err := read(*planFile, &planned); err != nil {
		return err
	}
	target, err := deliver.Container(planned)
	if err != nil {
		return err
	}
	store, err := registry.New()
	if err != nil {
		return err
	}
	container := bake.Container{File: target.Path, Repository: record.Place(record.Docker, planned.Repository, target.Name),
		Platform: record.Platforms(record.Docker)[0], Smoke: target.Smoke, Docker: bake.Docker(stderr, ""), Index: store.PushIndex,
		Wait: []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second}}
	switch args[0] {
	case "load":
		return container.Load(ctx)
	case "push":
		image, err := container.Push(ctx)
		if err != nil {
			return err
		}
		// The artifacts of cictl release.
		return write(stdout, map[string]string{target.Name: image})
	}
	return fmt.Errorf("unknown command container %s", args[0])
}

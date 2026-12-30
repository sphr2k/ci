package main

import (
	"context"
	"errors"
	"io"

	"github.com/sphr2k/ci/internal/module"
	"github.com/sphr2k/ci/internal/source"
)

// runModule needs GH_TOKEN with contents: write and actions: write, and a clone with the whole history.
func runModule(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: cictl module DIRECTORY")
	}
	client, err := githubClient(getenv)
	if err != nil {
		return err
	}
	clone, err := source.Open(".")
	if err != nil {
		return err
	}
	return module.Release(ctx, client, clone, getenv("GITHUB_SHA"), args[0], stderr)
}

package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/sphr2k/ci/internal/deploy"
	"github.com/sphr2k/ci/internal/registry"
)

// runDeploy takes its configuration from DEPLOYMENT, because it can contain secrets. OpenTofu starts it.
func runDeploy(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) error {
	if len(args) != 0 {
		return errors.New("usage: DEPLOYMENT=JSON cictl deploy")
	}
	config, err := deploy.Parse(getenv("DEPLOYMENT"))
	if err != nil {
		return err
	}
	store, err := registry.New()
	if err != nil {
		return err
	}
	// The proxy of a runner is not meant for the deployed service.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return deploy.Run(ctx, deploy.Environment{Registry: store, Transport: transport, Getenv: getenv, Log: stdout, Pause: time.Second}, config)
}

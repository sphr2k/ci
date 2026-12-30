// Package module releases the Go modules of sphr2k/ci that other repositories import. All that Go needs is a Git tag, so
// they have no artifacts and no signed record.
package module

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/google/go-github/v94/github"

	"github.com/sphr2k/ci/internal/hub"
	"github.com/sphr2k/ci/internal/inventory"
	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/product"
	"github.com/sphr2k/ci/internal/source"
	"github.com/sphr2k/ci/internal/updates"
	"github.com/sphr2k/ci/internal/version"
)

const repository = "sphr2k/ci"

// Release tags a tested commit of main if the module has changed since its last version, and starts the update run. It can
// be repeated: a commit is released once, and not at all after a newer one.
//
// GitHub Actions has to run one release at a time.
func Release(ctx context.Context, client *github.Client, clone *source.Repository, commit, directory string, log io.Writer) error {
	p, err := product.Module(directory)
	if err != nil {
		return err
	}
	// The tags of the clone can be older than another run's release.
	released, err := inventory.Collect(ctx, client, repository)
	if err != nil {
		return err
	}
	decision, err := decide(p, released.Tags, commit, clone)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(log, "%s: %s\n", strings.TrimSpace(string(decision.Action)+" "+decision.Tag), decision.Reason); err != nil {
		return err
	}
	switch decision.Action {
	case plan.None:
		return nil
	case plan.Build:
		target, err := hub.New(client, repository)
		if err != nil {
			return err
		}
		if err := target.CreateRelease(ctx, decision.Tag, commit, decision.Notes); err != nil {
			return err
		}
	}
	return updates.Start(ctx, client)
}

func decide(p product.Product, tags map[string]string, commit string, clone *source.Repository) (plan.Decision, error) {
	var last plan.Release
	for tag, source := range tags {
		if number, found := strings.CutPrefix(tag, p.Prefix()); found && version.Stable(number) && (last.Tag == "" || version.Compare(number, last.Tag) > 0) {
			last = plan.Release{Tag: number, Source: source}
		}
	}
	switch last.Source {
	case "":
		return plan.Decision{}, fmt.Errorf("%s has no version yet", p.Name)
	case commit:
		return plan.Decision{Action: plan.Recover, Tag: p.Tag(last.Tag), Reason: "released from this commit, only the update run is started again"}, nil
	}
	return plan.Next(p, last, commit, clone)
}

// Package deliver releases what a plan has decided and the builders have built.
package deliver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/sphr2k/ci/internal/attest"
	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/product"
	"github.com/sphr2k/ci/internal/proof"
	"github.com/sphr2k/ci/internal/record"
	"github.com/sphr2k/ci/internal/registry"
	"github.com/sphr2k/ci/internal/release"
)

// Result is what a run has released.
type Result struct {
	// Version is empty for a channel without versions.
	Version string `json:"version,omitempty"`
	// Source is the released commit. For a completed reservation it is an earlier one.
	Source string `json:"source"`
	// Record is the signed release record, REPOSITORY@DIGEST.
	Record string `json:"record"`
}

// Place is where a release goes, and who signs it.
type Place struct {
	Registry *registry.Client
	GitHub   release.GitHub
	Issuer   proof.Issuer
}

// Release publishes one product of a plan as the running job. Artifacts maps the name of each artifact to
// REPOSITORY@DIGEST. To complete an earlier release, none are needed.
func Release(ctx context.Context, to Place, job attest.Job, planned plan.Plan, name string, artifacts map[string]string) (Result, error) {
	p := release.Publisher{Repository: job.Repository, Registry: to.Registry, GitHub: to.GitHub, Evidence: to.Issuer}
	if planned.Repository != job.Repository || planned.Source != job.Commit {
		return Result{}, errors.New("the plan was made for another repository or commit")
	}
	at := slices.IndexFunc(planned.Products, func(candidate plan.Product) bool { return candidate.Name == name })
	if at < 0 {
		return Result{}, fmt.Errorf("the plan has no product %q", name)
	}
	item := planned.Products[at]
	decision := item.Release
	if item.Error != "" {
		return Result{}, errors.New(item.Error)
	}
	versioned := item.Kind == product.Go || item.Kind == product.Images
	switch decision.Action {
	case plan.Recover:
		if versioned {
			released, err := p.Resume(ctx, decision.ReleaseID)
			if err != nil {
				return Result{}, err
			}
			return result(released)
		}
		if item.Kind == product.Workers {
			return named(ctx, p, planned.Source, decision)
		}
		return Result{}, errors.New("data has no reservation to complete")
	case plan.Build:
	default:
		return Result{}, fmt.Errorf("the plan releases nothing: %s", decision.Reason)
	}

	if item.Kind == product.Workers {
		// An earlier attempt was interrupted after the promotion. Its artifacts stay the release of this commit.
		digest, err := p.Promoted(ctx, planned.Source)
		if err != nil {
			return Result{}, err
		}
		if digest != "" {
			return promote(ctx, p, digest, release.MainChannel, decision)
		}
	}
	candidate := record.Release{Schema: record.Continuous, Repository: job.Repository, Source: job.Commit, Signer: signer(job)}
	if versioned {
		candidate.Schema, candidate.Version, candidate.Previous, candidate.Breaking = record.Versioned, decision.Version, decision.Previous, decision.Breaking
		if item.Kind == product.Go {
			candidate.Product = item.Name
		}
	}
	components, err := Match(item, artifacts)
	if err != nil {
		return Result{}, err
	}
	if candidate, err = release.Assemble(ctx, to.Registry, candidate, components); err != nil {
		return Result{}, err
	}
	if item.Kind == product.Images {
		// The images were built on a runner of the caller. This workflow vouches for them, on one of GitHub.
		for _, name := range slices.Sorted(maps.Keys(candidate.Artifacts)) {
			if err := to.Issuer.SignArtifact(ctx, candidate, name, nil); err != nil {
				return Result{}, err
			}
		}
	}
	if versioned {
		if err := p.Publish(ctx, candidate, decision.Notes); err != nil {
			return Result{}, err
		}
		return result(candidate)
	}
	digest, err := p.Qualify(ctx, candidate)
	if err != nil {
		return Result{}, err
	}
	channel := release.MainChannel
	if item.Kind == product.Data {
		channel = decision.Channel
	}
	return promote(ctx, p, digest, channel, decision)
}

func result(released record.Release) (Result, error) {
	data, err := released.Encode()
	if err != nil {
		return Result{}, err
	}
	digest, err := record.Digest(data)
	return Result{released.Version, released.Source, record.Location(released.Repository) + "@" + digest}, err
}

func promote(ctx context.Context, p release.Publisher, digest, channel string, decision plan.Decision) (Result, error) {
	released, err := p.Advance(ctx, digest, channel)
	if err != nil {
		return Result{}, err
	}
	if decision.Version == "" {
		return Result{Source: released.Source, Record: record.Location(p.Repository) + "@" + digest}, nil
	}
	return named(ctx, p, released.Source, decision)
}

func named(ctx context.Context, p release.Publisher, commit string, decision plan.Decision) (Result, error) {
	source, digest, err := p.Name(ctx, commit, decision.Version, decision.Notes)
	if err != nil {
		return Result{}, err
	}
	return Result{decision.Version, source, record.Location(p.Repository) + "@" + digest}, nil
}

// Collect merges the files of several build jobs, each a JSON object of artifact names and REPOSITORY@DIGEST.
func Collect(directory string) (map[string]string, error) {
	result := map[string]string{}
	if directory == "" {
		return result, nil
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		text, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			return nil, err
		}
		var built map[string]string
		if err := json.Unmarshal(text, &built); err != nil {
			return nil, fmt.Errorf("%s: %w", entry.Name(), err)
		}
		for name, image := range built {
			if result[name] != "" {
				return nil, fmt.Errorf("several jobs have built %s", name)
			}
			result[name] = image
		}
	}
	return result, nil
}

// Match compares the built artifacts with the declared ones. A missing artifact stops the release, and an undeclared one too.
func Match(item plan.Product, artifacts map[string]string) (map[string]release.Component, error) {
	result := map[string]release.Component{}
	for _, target := range item.Build {
		if target.Kind == "bake" {
			// The Bake file names the images.
			for name, image := range artifacts {
				result[name] = release.Component{Builder: record.Images, Image: image}
			}
			continue
		}
		name, builder := item.Artifact(target), ""
		switch {
		case target.Kind == "cli":
			builder = record.GoCLI
		case target.Kind == "provider":
			builder = record.Provider
		case target.Kind == "worker" || target.Kind == "data":
			builder = record.Packages
		case target.Kind == "image" && item.Kind == product.Go:
			builder = record.GoImage
		case target.Kind == "image":
			builder = record.Docker
		default:
			return nil, fmt.Errorf("unknown kind of artifact %q", target.Kind)
		}
		image, built := artifacts[name]
		if !built {
			return nil, fmt.Errorf("%s was not built", name)
		}
		result[name] = release.Component{Builder: builder, Image: image}
	}
	for _, name := range slices.Sorted(maps.Keys(artifacts)) {
		if _, declared := result[name]; !declared {
			return nil, fmt.Errorf("the plan does not know the artifact %s", name)
		}
	}
	return result, nil
}

// Package inventory reads what a repository has released, from GitHub and from the registry. GitHub shows drafts only to a
// token that may write contents, so this runs in a job of its own, which runs no code of the repository.
package inventory

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/go-github/v94/github"
	"oras.land/oras-go/v2/registry/remote/errcode"

	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/product"
	"github.com/sphr2k/ci/internal/record"
)

// Collect reads main, all releases and all tags once.
func Collect(ctx context.Context, client *github.Client, repository string) (plan.Inventory, error) {
	result := plan.Inventory{Releases: []plan.Release{}, Tags: map[string]string{}}
	owner, name, found := strings.Cut(repository, "/")
	if !found {
		return result, fmt.Errorf("invalid repository %q", repository)
	}
	branch, _, err := client.Repositories.GetBranch(ctx, owner, name, "main", 0)
	if err != nil {
		return result, err
	}
	result.Main = plan.Branch{SHA: branch.GetCommit().GetSHA(), Protected: branch.GetProtected()}
	options := &github.ListOptions{PerPage: 100}
	for {
		page, response, err := client.Repositories.ListReleases(ctx, owner, name, options)
		if err != nil {
			return result, err
		}
		for _, release := range page {
			result.Releases = append(result.Releases, plan.Release{
				ID: release.GetID(), Tag: release.GetTagName(), Draft: release.GetDraft(), Prerelease: release.GetPrerelease(),
				Immutable: release.GetImmutable(), Source: release.GetTargetCommitish()})
		}
		if response.NextPage == 0 {
			break
		}
		options.Page = response.NextPage
	}
	options = &github.ListOptions{PerPage: 100}
	for {
		page, response, err := client.Repositories.ListTags(ctx, owner, name, options)
		if err != nil {
			return result, err
		}
		for _, tag := range page {
			result.Tags[tag.GetName()] = tag.GetCommit().GetSHA()
		}
		if response.NextPage == 0 {
			return result, nil
		}
		options.Page = response.NextPage
	}
}

// Records are the release records in the registry.
type Records interface {
	Resolve(ctx context.Context, repository, tag string) (string, error)
	PullRecord(ctx context.Context, repository, digest string) ([]byte, error)
}

// Channels returns the commit of the newest release of all data that a push releases. It checks no signature, because a plan
// authorizes nothing. A missing channel leads to a release.
func Channels(ctx context.Context, records Records, repository string, products []product.Product) (map[string]string, error) {
	result := map[string]string{}
	for _, p := range products {
		if !p.OnPush {
			continue
		}
		location := record.Location(repository)
		digest, err := records.Resolve(ctx, location, p.Channel())
		// A registry may refuse a package that does not exist yet, instead of saying so.
		if answer, ok := errors.AsType[*errcode.ErrorResponse](err); digest == "" && err == nil || ok && answer.StatusCode == http.StatusForbidden {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.Channel(), err)
		}
		data, err := records.PullRecord(ctx, location, digest)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.Channel(), err)
		}
		release, err := record.Decode(data, repository)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.Channel(), err)
		}
		result[p.Channel()] = release.Source
	}
	return result, nil
}

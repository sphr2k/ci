// Package inventory reads what a repository has released from GitHub. GitHub shows drafts only to a token that may
// write contents, so this runs in a job of its own, without the code of the repository.
package inventory

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/go-github/v94/github"

	"github.com/sphr2k/ci/internal/plan"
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

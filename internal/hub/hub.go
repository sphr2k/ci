// Package hub reads and writes the releases and tags of one repository on GitHub.
package hub

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/go-github/v94/github"

	"github.com/sphr2k/ci/internal/release"
)

// Client needs a token that may write contents. GitHub hides drafts from every other one.
type Client struct {
	github      *github.Client
	owner, name string
}

func New(client *github.Client, repository string) (*Client, error) {
	owner, name, _ := strings.Cut(repository, "/")
	if owner == "" || name == "" || strings.Contains(name, "/") {
		return nil, fmt.Errorf("invalid repository %q", repository)
	}
	return &Client{client, owner, name}, nil
}

// Main returns the tip of main. A release needs it to be protected.
func (c *Client) Main(ctx context.Context) (string, error) {
	branch, _, err := c.github.Repositories.GetBranch(ctx, c.owner, c.name, "main", 0)
	if err != nil {
		return "", err
	}
	if !branch.GetProtected() || branch.GetCommit().GetSHA() == "" {
		return "", errors.New("main has to be protected")
	}
	return branch.GetCommit().GetSHA(), nil
}

// Ancestor reports whether older comes before newer.
func (c *Client) Ancestor(ctx context.Context, older, newer string) (bool, error) {
	result, _, err := c.github.Repositories.CompareCommits(ctx, c.owner, c.name, older, newer, &github.ListOptions{PerPage: 1})
	if err != nil {
		return false, err
	}
	return result.GetStatus() == "ahead" && result.GetMergeBaseCommit().GetSHA() == older, nil
}

func reservation(r *github.RepositoryRelease) release.Reservation {
	return release.Reservation{ID: r.GetID(), Tag: r.GetTagName(), Commit: r.GetTargetCommitish(), Body: r.GetBody(), Draft: r.GetDraft(),
		Immutable: r.GetImmutable(), Prerelease: r.GetPrerelease(), Assets: len(r.Assets)}
}

// Release reads a release or draft by its number.
func (c *Client) Release(ctx context.Context, id int64) (release.Reservation, error) {
	found, _, err := c.github.Repositories.GetRelease(ctx, c.owner, c.name, id)
	if err != nil {
		return release.Reservation{}, err
	}
	return reservation(found), nil
}

// Find returns the release or draft of a tag, or nil. GitHub cannot look up drafts by their tag.
func (c *Client) Find(ctx context.Context, tag string) (*release.Reservation, error) {
	var result *release.Reservation
	for found, err := range c.github.Repositories.ListReleasesIter(ctx, c.owner, c.name, &github.ListOptions{PerPage: 100}) {
		if err != nil {
			return nil, err
		}
		if found.GetTagName() != tag {
			continue
		}
		if result != nil {
			return nil, fmt.Errorf("%s has several releases on GitHub", tag)
		}
		result = new(reservation(found))
	}
	return result, nil
}

// CreateDraft reserves a version.
func (c *Client) CreateDraft(ctx context.Context, draft release.Reservation) (release.Reservation, error) {
	created, _, err := c.github.Repositories.CreateRelease(ctx, c.owner, c.name, github.CreateReleaseRequest{TagName: draft.Tag,
		TargetCommitish: &draft.Commit, Name: &draft.Tag, Body: &draft.Body, Draft: new(true), Prerelease: new(false)})
	if err != nil {
		return release.Reservation{}, err
	}
	return reservation(created), nil
}

// Publish turns a draft into a release.
func (c *Client) Publish(ctx context.Context, id int64, body string, latest bool) error {
	_, _, err := c.github.Repositories.UpdateRelease(ctx, c.owner, c.name, id,
		github.UpdateReleaseRequest{Draft: new(false), Body: &body, MakeLatest: new(strconv.FormatBool(latest))})
	return err
}

// Delete removes a release or draft, but no Git tag.
func (c *Client) Delete(ctx context.Context, id int64) error {
	_, err := c.github.Repositories.DeleteRelease(ctx, c.owner, c.name, id)
	return err
}

// Upload adds a file to a draft and returns the digest that GitHub has computed, such as sha256:HEX.
func (c *Client) Upload(ctx context.Context, id int64, path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	asset, _, err := c.github.Repositories.UploadReleaseAsset(ctx, c.owner, c.name, id, &github.UploadOptions{Name: filepath.Base(path)}, file)
	return asset.GetDigest(), err
}

// CreateRelease publishes a version that has no artifacts. GitHub creates its Git tag in the same request, so there is
// never one without the other. It asks GitHub not to make it the latest release. GitHub still shows it as that in a
// repository without other releases, such as this one.
func (c *Client) CreateRelease(ctx context.Context, tag, commit, body string) error {
	_, _, err := c.github.Repositories.CreateRelease(ctx, c.owner, c.name, github.CreateReleaseRequest{TagName: tag,
		TargetCommitish: &commit, Name: &tag, Body: &body, MakeLatest: new("false")})
	return err
}

// TagCommit returns the commit of a Git tag, or an empty string if there is no such tag.
func (c *Client) TagCommit(ctx context.Context, tag string) (string, error) {
	// GitHub returns every tag that starts with this name.
	found, _, err := c.github.Git.ListMatchingRefs(ctx, c.owner, c.name, "tags/"+tag)
	if err != nil {
		return "", err
	}
	for _, ref := range found {
		if ref.GetRef() != "refs/tags/"+tag {
			continue
		}
		if ref.GetObject().GetType() != "commit" || ref.GetObject().GetSHA() == "" {
			return "", fmt.Errorf("the Git tag %s does not point to a commit", tag)
		}
		return ref.GetObject().GetSHA(), nil
	}
	return "", nil
}

// CreateTag fails if the tag exists.
func (c *Client) CreateTag(ctx context.Context, tag, commit string) error {
	_, _, err := c.github.Git.CreateRef(ctx, c.owner, c.name, github.CreateRef{Ref: "refs/tags/" + tag, SHA: commit})
	return err
}

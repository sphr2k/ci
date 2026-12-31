// Package app releases a macOS app as a ZIP and its SHA-256 on GitHub.
//
// The files go into a draft, which becomes an immutable release once they are complete. GitHub creates the Git tag in
// that last step. So an interrupted release leaves a draft at most, and the next one replaces it.
package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/product"
	"github.com/sphr2k/ci/internal/release"
)

// GitHub is the access to the releases of the source repository.
type GitHub interface {
	Main(ctx context.Context) (string, error)
	Find(ctx context.Context, tag string) (*release.Reservation, error)
	Release(ctx context.Context, id int64) (release.Reservation, error)
	CreateDraft(ctx context.Context, draft release.Reservation) (release.Reservation, error)
	Delete(ctx context.Context, id int64) error
	// Upload returns the digest that GitHub has computed, such as sha256:HEX.
	Upload(ctx context.Context, id int64, path string) (string, error)
	Publish(ctx context.Context, id int64, body string, latest bool) error
}

// File is the name of the ZIP of a version.
func File(name, version string) string {
	return fmt.Sprintf("%s-%s-mac-arm64.zip", name, strings.TrimPrefix(version, "v"))
}

// Release publishes the app of a plan from a directory with its ZIP.
func Release(ctx context.Context, github GitHub, planned plan.Plan, repository, commit, directory string) error {
	if planned.Repository != repository || planned.Source != commit {
		return errors.New("the plan was made for another repository or commit")
	}
	if len(planned.Products) != 1 || planned.Products[0].Kind != product.App || len(planned.Products[0].Build) != 1 {
		return errors.New("the plan builds no macOS app")
	}
	item := planned.Products[0]
	decision := item.Release
	if decision.Action != plan.Build {
		return fmt.Errorf("the plan releases nothing: %s", decision.Reason)
	}
	archive := filepath.Join(directory, File(item.Build[0].Name, decision.Version))
	sum, err := hash(archive)
	if err != nil {
		return err
	}
	checksum := archive + ".sha256"
	if err := os.WriteFile(checksum, []byte(sum+"  "+filepath.Base(archive)+"\n"), 0o600); err != nil {
		return err
	}

	found, err := github.Find(ctx, decision.Tag)
	if err != nil {
		return err
	}
	if found != nil && !found.Draft {
		return fmt.Errorf("%s is already released", decision.Tag)
	}
	if err := requireTip(ctx, github, commit); err != nil {
		return err
	}
	if found != nil {
		if err := github.Delete(ctx, found.ID); err != nil {
			return err
		}
	}
	draft, err := github.CreateDraft(ctx, release.Reservation{Tag: decision.Tag, Commit: commit, Body: decision.Notes, Draft: true})
	if err != nil {
		return err
	}
	files := []string{archive, checksum}
	for _, file := range files {
		want, err := hash(file)
		if err != nil {
			return err
		}
		if got, err := github.Upload(ctx, draft.ID, file); err != nil || got != "sha256:"+want {
			return errors.Join(err, fmt.Errorf("GitHub has not stored %s completely", filepath.Base(file)))
		}
	}
	if err := requireTip(ctx, github, commit); err != nil {
		return err
	}
	if err := github.Publish(ctx, draft.ID, decision.Notes, true); err != nil {
		return err
	}
	published, err := github.Release(ctx, draft.ID)
	if err != nil {
		return err
	}
	if published.Draft || !published.Immutable || published.Tag != decision.Tag || published.Commit != commit || published.Assets != len(files) {
		return fmt.Errorf("GitHub does not show %s as an immutable release with %d files", decision.Tag, len(files))
	}
	return nil
}

func requireTip(ctx context.Context, github GitHub, commit string) error {
	tip, err := github.Main(ctx)
	if err != nil {
		return err
	}
	if tip != commit {
		return fmt.Errorf("%.12s is not its newest commit: %w", commit, release.ErrStale)
	}
	return nil
}

func hash(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

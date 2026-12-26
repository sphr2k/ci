// Package gittest creates small Git repositories for tests.
package gittest

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Repository is a clone in a temporary directory.
type Repository struct {
	t         *testing.T
	git       *git.Repository
	Directory string
	clock     time.Time
}

// New creates an empty repository.
func New(t *testing.T) *Repository {
	t.Helper()
	directory := t.TempDir()
	repository, err := git.PlainInit(directory, false)
	if err != nil {
		t.Fatal(err)
	}
	return &Repository{t, repository, directory, time.Unix(1_800_000_000, 0)}
}

// Commit writes files and commits them. A nil content deletes the file. Without parents, the commit follows HEAD.
func (r *Repository) Commit(message string, files map[string]*string, parents ...string) string {
	r.t.Helper()
	tree, err := r.git.Worktree()
	if err != nil {
		r.t.Fatal(err)
	}
	for name, content := range files {
		path := filepath.Join(r.Directory, name)
		if content == nil {
			_, err = tree.Remove(name)
		} else if err = os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
			if err = os.WriteFile(path, []byte(*content), 0o600); err == nil {
				_, err = tree.Add(name)
			}
		}
		if err != nil {
			r.t.Fatal(err)
		}
	}
	r.clock = r.clock.Add(time.Minute)
	author := &object.Signature{Name: "Fixture", Email: "fixture@example.test", When: r.clock}
	options := &git.CommitOptions{Author: author, AllowEmptyCommits: true}
	for _, parent := range parents {
		options.Parents = append(options.Parents, plumbing.NewHash(parent))
	}
	commit, err := tree.Commit(message, options)
	if err != nil {
		r.t.Fatal(err)
	}
	return commit.String()
}

// Files turns alternating names and contents into the argument of Commit.
func Files(pairs ...string) map[string]*string {
	result := map[string]*string{}
	for i := 0; i < len(pairs); i += 2 {
		result[pairs[i]] = &pairs[i+1]
	}
	return result
}

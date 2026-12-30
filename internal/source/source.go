// Package source reads the Git history of a product repository. It never reads the working tree, so a local plan and a
// hosted one see the same commit.
package source

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/utils/merkletrie"
)

// Repository is a local clone.
type Repository struct{ git *git.Repository }

// Open opens the clone or worktree that contains the directory.
func Open(directory string) (*Repository, error) {
	repository, err := git.PlainOpenWithOptions(directory, &git.PlainOpenOptions{DetectDotGit: true, EnableDotGitCommonDir: true})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", directory, err)
	}
	return &Repository{repository}, nil
}

func (r *Repository) commit(revision string) (*object.Commit, error) {
	commit, err := r.git.CommitObject(plumbing.NewHash(revision))
	if err != nil {
		return nil, fmt.Errorf("commit %s: %w", revision, err)
	}
	return commit, nil
}

// Time returns when the commit that is checked out was committed.
func (r *Repository) Time() (time.Time, error) {
	head, err := r.git.Head()
	if err != nil {
		return time.Time{}, err
	}
	commit, err := r.commit(head.Hash().String())
	if err != nil {
		return time.Time{}, err
	}
	return commit.Committer.When, nil
}

// Export writes the regular files below a path of a commit into a directory. Links and submodules are left out.
func (r *Repository) Export(revision, below, directory string) error {
	commit, err := r.commit(revision)
	if err != nil {
		return err
	}
	tree, err := commit.Tree()
	if err != nil {
		return err
	}
	if below = path.Clean(below); below != "." {
		if tree, err = tree.Tree(below); err != nil {
			return fmt.Errorf("%s in commit %s: %w", below, revision, err)
		}
	}
	return tree.Files().ForEach(func(file *object.File) error {
		if !file.Mode.IsRegular() && file.Mode != filemode.Executable {
			return nil
		}
		if !filepath.IsLocal(file.Name) {
			return fmt.Errorf("invalid file %q", file.Name)
		}
		return export(file, filepath.Join(directory, file.Name))
	})
}

func export(file *object.File, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	content, err := file.Reader()
	if err != nil {
		return err
	}
	defer func() { _ = content.Close() }()
	target, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(target, content)
	return errors.Join(err, target.Close())
}

// Files returns the paths of all files in a commit.
func (r *Repository) Files(revision string) ([]string, error) {
	commit, err := r.commit(revision)
	if err != nil {
		return nil, err
	}
	tree, err := commit.Tree()
	if err != nil {
		return nil, err
	}
	walker := object.NewTreeWalker(tree, true, nil)
	defer walker.Close()
	var files []string
	for {
		name, entry, err := walker.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return files, nil
			}
			return nil, err
		}
		if entry.Mode != filemode.Dir {
			files = append(files, name)
		}
	}
}

// Read returns a file of a commit. A missing file is reported as false.
func (r *Repository) Read(revision, path string) (string, bool, error) {
	commit, err := r.commit(revision)
	if err != nil {
		return "", false, err
	}
	file, err := commit.File(path)
	if errors.Is(err, object.ErrFileNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	content, err := file.Contents()
	return content, err == nil, err
}

// Parent returns the first parent of a commit. For the merge commit of a pull request that is its base.
func (r *Repository) Parent(revision string) (string, error) {
	commit, err := r.commit(revision)
	if err != nil {
		return "", err
	}
	if len(commit.ParentHashes) == 0 {
		return "", fmt.Errorf("commit %s has no parent", revision)
	}
	return commit.ParentHashes[0].String(), nil
}

// Changed returns the paths that differ between two commits. A renamed file counts with both names.
func (r *Repository) Changed(from, to string) ([]string, error) {
	var trees [2]*object.Tree
	for i, revision := range []string{from, to} {
		commit, err := r.commit(revision)
		if err != nil {
			return nil, err
		}
		if trees[i], err = commit.Tree(); err != nil {
			return nil, err
		}
	}
	changes, err := object.DiffTree(trees[0], trees[1])
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, change := range changes {
		action, err := change.Action()
		if err != nil {
			return nil, err
		}
		if action == merkletrie.Insert {
			paths = append(paths, change.To.Name)
		} else {
			paths = append(paths, change.From.Name)
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

// Ancestor reports whether older is newer or one of its ancestors.
func (r *Repository) Ancestor(older, newer string) (bool, error) {
	left, err := r.commit(older)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	right, err := r.commit(newer)
	if err != nil {
		return false, err
	}
	return left.IsAncestor(right)
}

// Commit is a commit on the first-parent history of main, usually one merged pull request.
type Commit struct {
	Revision string
	Message  string
	Changed  []string
}

// Since returns the first-parent commits after base up to head, oldest first.
func (r *Repository) Since(base, head string) ([]Commit, error) {
	released := map[string]bool{}
	for current := base; ; {
		released[current] = true
		commit, err := r.commit(current)
		if err != nil {
			return nil, err
		}
		if len(commit.ParentHashes) == 0 {
			break
		}
		current = commit.ParentHashes[0].String()
	}
	var result []Commit
	for current := head; !released[current]; {
		commit, err := r.commit(current)
		if err != nil {
			return nil, err
		}
		parent, err := r.Parent(current)
		if err != nil {
			return nil, err
		}
		changed, err := r.Changed(parent, current)
		if err != nil {
			return nil, err
		}
		result = append(result, Commit{current, commit.Message, changed})
		current = parent
	}
	slices.Reverse(result)
	return result, nil
}

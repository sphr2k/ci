package source

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/sphr2k/ci/internal/gittest"
)

func run(t *testing.T, directory string, args ...string) []byte {
	t.Helper()
	command := exec.CommandContext(t.Context(), "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	command.Dir, command.Stderr = directory, t.Output()
	output, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// start returns a repository with an executable and a link, and a working tree that has changed since.
func start(t *testing.T) (directory, commit string, repository *Repository) {
	repo := gittest.New(t)
	repo.Commit("feat: a", gittest.Files("README.md", "r", "app/lock", "one\r\ntwo\n", "app/lib/a.js", "a"))
	if err := errors.Join(os.WriteFile(filepath.Join(repo.Directory, "app/run"), []byte("#!"), 0o755), os.Symlink("lock", filepath.Join(repo.Directory, "app/link"))); err != nil {
		t.Fatal(err)
	}
	run(t, repo.Directory, "add", "app/run", "app/link")
	run(t, repo.Directory, "commit", "--quiet", "-m", "feat: b")
	if err := os.WriteFile(filepath.Join(repo.Directory, "app/lock"), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	repository, err := Open(filepath.Join(repo.Directory, "app"))
	if err != nil {
		t.Fatal(err)
	}
	return repo.Directory, strings.TrimSpace(string(run(t, repo.Directory, "rev-parse", "HEAD"))), repository
}

func TestTimeIsThatOfGit(t *testing.T) {
	directory, _, repository := start(t)
	want := strings.TrimSpace(string(run(t, directory, "show", "--no-patch", "--format=%ct", "HEAD")))
	if got, err := repository.Time(); err != nil || strconv.FormatInt(got.Unix(), 10) != want {
		t.Errorf("got %v, %v, want %s", got, err, want)
	}
}

func TestExportHasTheFilesOfGitArchive(t *testing.T) {
	directory, commit, repository := start(t)
	for path, tree := range map[string]string{".": commit, "app": commit + ":app", "./app/lib": commit + ":app/lib"} {
		want := map[string]string{}
		for archive := tar.NewReader(bytes.NewReader(run(t, directory, "archive", "--format=tar", tree))); ; {
			entry, err := archive.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if entry.Typeflag == tar.TypeReg {
				content, _ := io.ReadAll(archive)
				want[entry.Name] = string(content)
			}
		}
		target, got := t.TempDir(), map[string]string{}
		if err := repository.Export(commit, path, target); err != nil {
			t.Fatal(err)
		}
		if err := filepath.WalkDir(target, func(file string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			name, _ := filepath.Rel(target, file)
			content, err := os.ReadFile(file)
			got[name] = string(content)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(want) == 0 || !maps.Equal(got, want) {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
	for path, revision := range map[string]string{"missing": commit, "app": strings.Repeat("0", 40)} {
		if err := repository.Export(revision, path, t.TempDir()); err == nil {
			t.Errorf("exported %s of %s", path, revision)
		}
	}
}

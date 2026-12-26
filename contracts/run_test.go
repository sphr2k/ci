package contracts

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/sphr2k/ci/internal/workflow"
)

const (
	uploadAction   = "actions/upload-artifact"
	downloadAction = "actions/download-artifact"
)

func root(t *testing.T) string {
	t.Helper()
	directory, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	return directory
}

func load(t *testing.T, name string) workflow.Workflow {
	t.Helper()
	result, err := workflow.Load(filepath.Join(root(t), ".github/workflows", name))
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func evaluate(t *testing.T, value string, context map[string]string) string {
	t.Helper()
	result, err := workflow.Evaluate(value, context)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// artifacts are the files a workflow run keeps. All attempts of a run share them.
type artifacts map[string]map[string][]byte

func (a artifacts) upload(name, file string, data []byte, overwrite bool) error {
	if _, exists := a[name]; exists && !overwrite {
		return fmt.Errorf("artifact %q exists already", name)
	}
	a[name] = map[string][]byte{file: data}
	return nil
}

// download merges every artifact that matches the pattern into one directory, like merge-multiple.
func (a artifacts) download(t *testing.T, pattern string) (directory string, names []string) {
	t.Helper()
	directory = t.TempDir()
	for name, files := range a {
		matches, err := path.Match(pattern, name)
		if err != nil {
			t.Fatal(err)
		}
		if !matches {
			continue
		}
		names = append(names, name)
		for file, data := range files {
			if err := os.WriteFile(filepath.Join(directory, file), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return directory, names
}

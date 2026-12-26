package contracts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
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

// script runs one of the scripts a workflow step calls and returns the outputs it leaves for later jobs.
func script(t *testing.T, directory string, env map[string]string, name string, args ...string) (map[string]string, error) {
	t.Helper()
	output := filepath.Join(t.TempDir(), "output")
	command := exec.Command("python3", append([]string{"-B", filepath.Join(root(t), "scripts/release", name)}, args...)...)
	command.Dir = directory
	command.Env = append(os.Environ(), "GITHUB_OUTPUT="+output)
	for key, value := range env {
		command.Env = append(command.Env, key+"="+value)
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
		return nil, fmt.Errorf("%s: %s", name, lines[len(lines)-1])
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	result := map[string]string{}
	for line := range strings.Lines(string(data)) {
		key, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		result[key] = value
	}
	return result, nil
}

func decode[T any](t *testing.T, value string) T {
	t.Helper()
	var result T
	if err := json.Unmarshal([]byte(value), &result); err != nil {
		t.Fatalf("%s: %v", value, err)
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

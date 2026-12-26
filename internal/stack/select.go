// Package stack finds the OpenTofu stacks that a change concerns and resolves what a stack needs before OpenTofu runs.
//
// A stack is a directory stacks/NAME with its root in tofu/. What every root needs, such as the backend, is in
// stacks/*.tf. Optional are release-pin.json with the release that the stack rolls out, and stack.json, see Config.
package stack

import (
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/sphr2k/ci/internal/source"
)

// caller starts the deployment, so a change of it concerns every stack.
const caller = ".github/workflows/ci.yml"

var (
	stackName   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	localModule = regexp.MustCompile(`(?m)^\s*source\s*=\s*"(\.\.?/[^"]+)"`)
)

// Selection is what a change concerns.
type Selection struct {
	// Stacks exist and use a changed file, before or after the change.
	Stacks []string `json:"stacks"`
	// Removed stacks have lost their root. Their resources still exist: nothing is destroyed because of it.
	Removed []string `json:"removed"`
}

// Select compares two commits.
func Select(repo *source.Repository, base, head string) (Selection, error) {
	result := Selection{Stacks: []string{}, Removed: []string{}}
	changed, err := repo.Changed(base, head)
	if err != nil {
		return result, err
	}
	before, err := inventory(repo, base)
	if err != nil {
		return result, err
	}
	after, err := inventory(repo, head)
	if err != nil {
		return result, err
	}
	for _, name := range slices.Sorted(maps.Keys(after)) {
		// A deleted file is only known to the old side, a new one only to the new side.
		used := append(slices.Clone(before[name]), after[name]...)
		if slices.ContainsFunc(changed, func(file string) bool { return uses(used, file) }) {
			result.Stacks = append(result.Stacks, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(before)) {
		if _, exists := after[name]; !exists {
			result.Removed = append(result.Removed, name)
		}
	}
	return result, nil
}

// uses matches a file, or everything below a path that ends with a slash.
func uses(paths []string, file string) bool {
	return slices.ContainsFunc(paths, func(path string) bool {
		return file == path || strings.HasSuffix(path, "/") && strings.HasPrefix(file, path)
	})
}

// inventory returns what each stack of a commit depends on.
func inventory(repo *source.Repository, revision string) (map[string][]string, error) {
	files, err := repo.Files(revision)
	if err != nil {
		return nil, err
	}
	present := map[string]bool{}
	directories := map[string][]string{}
	shared := []string{caller}
	stacks := map[string][]string{}
	for _, file := range files {
		present[file] = true
		directories[path.Dir(file)] = append(directories[path.Dir(file)], file)
		if path.Dir(file) == "stacks" && path.Ext(file) == ".tf" {
			shared = append(shared, file)
		}
		if parts := strings.SplitN(file, "/", 4); len(parts) == 4 && parts[0] == "stacks" && parts[2] == "tofu" && stackName.MatchString(parts[1]) {
			stacks[parts[1]] = nil
		}
	}
	for name := range stacks {
		directory := "stacks/" + name + "/"
		used := append(slices.Clone(shared), directory)
		modules, err := modules(repo, revision, directory+"tofu", directories)
		if err != nil {
			return nil, err
		}
		for _, module := range modules {
			used = append(used, module+"/")
		}
		config, err := read(repo, revision, name)
		if err != nil {
			return nil, err
		}
		if config.CLIConfig != "" {
			used = append(used, path.Clean(config.CLIConfig))
		}
		// The scripts that roll out a release.
		if present[directory+"release-pin.json"] || present[directory+"setup.py"] || config.Setup != nil {
			used = append(used, "delivery/")
		}
		stacks[name] = used
	}
	return stacks, nil
}

// modules returns the local modules of an OpenTofu directory, including those they use themselves.
func modules(repo *source.Repository, revision, root string, directories map[string][]string) ([]string, error) {
	var found []string
	for open := []string{root}; len(open) > 0; {
		current := open[0]
		open = open[1:]
		for _, file := range directories[current] {
			if path.Ext(file) != ".tf" {
				continue
			}
			content, _, err := repo.Read(revision, file)
			if err != nil {
				return nil, err
			}
			for _, match := range localModule.FindAllStringSubmatch(content, -1) {
				module := path.Join(current, match[1])
				if strings.HasPrefix(module, "..") {
					return nil, fmt.Errorf("%s uses a module outside the repository", file)
				}
				if !slices.Contains(found, module) {
					found, open = append(found, module), append(open, module)
				}
			}
		}
	}
	return found, nil
}

// read returns stack.json of a commit. Selection ignores unknown fields, so it can read every older commit.
func read(repo *source.Repository, revision, name string) (Config, error) {
	var config Config
	file := "stacks/" + name + "/stack.json"
	content, exists, err := repo.Read(revision, file)
	if err != nil || !exists {
		return config, err
	}
	if err := json.Unmarshal([]byte(content), &config); err != nil {
		return config, fmt.Errorf("%s: %w", file, err)
	}
	return config, nil
}

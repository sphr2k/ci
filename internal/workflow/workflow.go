// Package workflow reads GitHub workflow declarations, so that tests exercise what a hosted run executes.
package workflow

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Workflow is the part of a workflow file that connects jobs with each other.
type Workflow struct {
	On   Triggers       `yaml:"on"`
	Jobs map[string]Job `yaml:"jobs"`
}

// Triggers are the events that a caller limits to some activities.
type Triggers struct {
	PullRequest struct {
		Types []string `yaml:"types"`
	} `yaml:"pull_request"`
}

// Job either runs steps or calls a reusable workflow.
type Job struct {
	Uses  string            `yaml:"uses"`
	With  map[string]string `yaml:"with"`
	Steps []Step            `yaml:"steps"`
}

// Step is one step of a job.
type Step struct {
	ID   string            `yaml:"id"`
	Uses string            `yaml:"uses"`
	With map[string]string `yaml:"with"`
}

// Load reads a workflow file.
func Load(path string) (Workflow, error) {
	var result Workflow
	data, err := os.ReadFile(path)
	if err != nil {
		return result, err
	}
	if err := yaml.Unmarshal(data, &result); err != nil {
		return result, fmt.Errorf("%s: %w", path, err)
	}
	return result, nil
}

// Action returns the inputs of the only step in a job that uses the named action.
func (w Workflow) Action(job, action string) (map[string]string, error) {
	var found []map[string]string
	for _, step := range w.Jobs[job].Steps {
		if name, _, _ := strings.Cut(step.Uses, "@"); name == action {
			found = append(found, step.With)
		}
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("job %q uses %s %d times, expected once", job, action, len(found))
	}
	return found[0], nil
}

var (
	expression = regexp.MustCompile(`\$\{\{(.*?)\}\}`)
	literal    = regexp.MustCompile(`^'([^']*)'$`)
	reference  = regexp.MustCompile(`^[a-z_]+(\.[a-zA-Z0-9_-]+)+$`)
)

// Evaluate resolves the expressions in a value. It knows references and `||` with strings, and rejects everything else,
// so that a test cannot pass on an expression it did not understand.
func Evaluate(value string, context map[string]string) (string, error) {
	var failure error
	result := expression.ReplaceAllStringFunc(value, func(match string) string {
		body := expression.FindStringSubmatch(match)[1]
		for _, operand := range strings.Split(body, "||") {
			operand = strings.TrimSpace(operand)
			if text := literal.FindStringSubmatch(operand); text != nil {
				if text[1] != "" {
					return text[1]
				}
				continue
			}
			resolved, known := context[operand]
			if !reference.MatchString(operand) || !known {
				failure = fmt.Errorf("cannot evaluate %q in %q", operand, value)
				return ""
			}
			if resolved != "" {
				return resolved
			}
		}
		return ""
	})
	return result, failure
}

package plan

import (
	"encoding/json"
	"fmt"
	"regexp"
)

const mainRef = "refs/heads/main"

var (
	revision   = regexp.MustCompile(`^[a-f0-9]{40}$`)
	repository = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)
)

// Event is what started a run.
type Event struct {
	// Name is pull_request, push, schedule or workflow_dispatch.
	Name       string `json:"name"`
	Repository string `json:"repository"`
	Ref        string `json:"ref"`
	// SHA is the commit that the run checks out. For a pull request that is its merge commit.
	SHA string `json:"sha"`
	// Protected says that Ref is a protected branch.
	Protected bool `json:"protected"`
	Private   bool `json:"private"`
	// TitleOnly is an edit of a pull request that keeps its commits and its base.
	TitleOnly bool `json:"titleOnly,omitempty"`
}

func (e Event) validate() error {
	switch e.Name {
	case "pull_request", "push", "schedule", "workflow_dispatch":
	default:
		return fmt.Errorf("unsupported event %q", e.Name)
	}
	if !repository.MatchString(e.Repository) || !revision.MatchString(e.SHA) {
		return fmt.Errorf("event without a repository or commit: %q, %q", e.Repository, e.SHA)
	}
	return nil
}

// EventFromActions describes the run of a GitHub job. `payload` is the content of GITHUB_EVENT_PATH.
func EventFromActions(getenv func(string) string, payload []byte) (Event, error) {
	var body struct {
		Action     string `json:"action"`
		Repository struct {
			Private *bool `json:"private"`
		} `json:"repository"`
		Changes struct {
			Base json.RawMessage `json:"base"`
		} `json:"changes"`
	}
	if err := json.Unmarshal(payload, &body); err != nil {
		return Event{}, fmt.Errorf("event payload: %w", err)
	}
	if body.Repository.Private == nil {
		return Event{}, fmt.Errorf("the event payload does not say whether the repository is private")
	}
	event := Event{
		Name: getenv("GITHUB_EVENT_NAME"), Repository: getenv("GITHUB_REPOSITORY"), Ref: getenv("GITHUB_REF"),
		SHA: getenv("GITHUB_SHA"), Protected: getenv("GITHUB_REF_PROTECTED") == "true", Private: *body.Repository.Private,
		TitleOnly: body.Action == "edited" && body.Changes.Base == nil,
	}
	return event, event.validate()
}

// Inventory is a snapshot of what a repository has released. It includes the tags, because those of a clone change with
// every fetch.
type Inventory struct {
	Main     Branch    `json:"main"`
	Releases []Release `json:"releases"`
	// Tags maps every Git tag to its commit.
	Tags map[string]string `json:"tags"`
}

// Branch is the state of the main branch.
type Branch struct {
	SHA       string `json:"sha"`
	Protected bool   `json:"protected"`
}

// Release is a GitHub release. A draft reserves its version.
type Release struct {
	ID         int64  `json:"id"`
	Tag        string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Immutable  bool   `json:"immutable"`
	Source     string `json:"target_commitish"`
}

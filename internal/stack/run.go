package stack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/google/go-github/v94/github"
)

// Mode is what a run does with a stack.
type Mode struct {
	// Command is plan or apply.
	Command string `json:"command"`
	// PullRequest has the plan. It is 0 for a commit without one.
	PullRequest int    `json:"pullRequest,omitempty"`
	Reason      string `json:"reason"`
}

// Decide says what a run on main does. An apply needs a merged pull request whose tip was planned: merging it is the
// approval of that plan. Workflow is the file name of the caller.
func Decide(ctx context.Context, api *github.Client, repository, commit, workflow string) (Mode, error) {
	owner, name, _ := strings.Cut(repository, "/")
	found, _, err := api.PullRequests.ListPullRequestsWithCommit(ctx, owner, name, commit, nil)
	if err != nil {
		return Mode{}, err
	}
	at := slices.IndexFunc(found, func(pull *github.PullRequest) bool {
		return !pull.GetMergedAt().IsZero() && pull.GetMergeCommitSHA() == commit
	})
	if at < 0 {
		return Mode{Command: "plan", Reason: "there is no merged pull request for " + commit}, nil
	}
	number, tip := found[at].GetNumber(), found[at].GetHead().GetSHA()
	runs, _, err := api.Actions.ListWorkflowRunsByFileName(ctx, owner, name, workflow,
		&github.ListWorkflowRunsOptions{Event: "pull_request", HeadSHA: tip, ListOptions: github.ListOptions{PerPage: 100}})
	if err != nil {
		return Mode{}, err
	}
	// GitHub returns nothing if it is asked for the status and the commit at once.
	if !slices.ContainsFunc(runs.WorkflowRuns, func(run *github.WorkflowRun) bool { return run.GetConclusion() == "success" }) {
		return Mode{Command: "plan", Reason: fmt.Sprintf("pull request #%d was merged without a successful plan of its tip %.12s. Open a new one to apply", number, tip)}, nil
	}
	return Mode{Command: "apply", PullRequest: number, Reason: fmt.Sprintf("pull request #%d is merged", number)}, nil
}

type change struct {
	Address string
	Mode    string
	Type    string
	Change  struct{ Actions []string }
}

// Review refuses a plan that deletes something, and an update that changes more than its release, because an update merges
// on its own. The owner accepts either with a label. Plan is the output of `tofu show -json`.
func Review(plan []byte, labels []string, update bool) error {
	var document struct {
		Format  string                                `json:"format_version"`
		Changes []change                              `json:"resource_changes"`
		Outputs map[string]struct{ Actions []string } `json:"output_changes"`
	}
	if err := json.Unmarshal(plan, &document); err != nil {
		return fmt.Errorf("plan: %w", err)
	}
	if document.Format == "" {
		return errors.New("this is no plan of OpenTofu")
	}
	var deleted []string
	other := false
	nothing := func(actions []string) bool { return slices.Equal(actions, []string{"no-op"}) }
	for _, resource := range document.Changes {
		// A terraform_data holds nothing. It is the marker of a release.
		if resource.Type == "terraform_data" {
			continue
		}
		other = other || !nothing(resource.Change.Actions)
		if resource.Mode == "managed" && slices.Contains(resource.Change.Actions, "delete") {
			deleted = append(deleted, resource.Address)
		}
	}
	for _, output := range document.Outputs {
		other = other || !nothing(output.Actions)
	}
	if len(deleted) > 0 && !slices.Contains(labels, "allow-destroy") {
		return fmt.Errorf("the plan deletes %s. Add the label allow-destroy to the pull request to accept", strings.Join(deleted, ", "))
	}
	if update && other && !slices.Contains(labels, "allow-changes") {
		return errors.New("this update changes more than the release. Add the label allow-changes to the pull request to accept")
	}
	return nil
}

// Backup copies the state of a stack below _backup/ in the same bucket.
type Backup struct {
	// Root is the initialized OpenTofu root of the stack.
	Root, Stack string
	// Transport is http.DefaultTransport if nil. Wait has the pauses before a request is repeated.
	Transport http.RoundTripper
	Wait      []time.Duration
}

// Copy reads the state with the stack's own credentials and writes the copy with other ones, which reach only the backup
// directory. It returns the name of the copy. The copy has the bytes of the stored object, so an encrypted state stays
// encrypted. An error never contains the state.
func (b Backup) Copy(ctx context.Context, read map[string]string, lease func(ctx context.Context) (map[string]string, error)) (string, error) {
	endpoint, bucket, key, err := b.target()
	if err != nil {
		return "", err
	}
	state, err := b.send(ctx, "reading the state", http.MethodGet, endpoint+"/"+bucket+"/"+key, read, nil)
	if err != nil {
		return "", err
	}
	var header struct{ Serial *int64 }
	if json.Unmarshal(state, &header) != nil || header.Serial == nil {
		return "", errors.New("the stored state has no serial")
	}
	write, err := lease(ctx)
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("_backup/%s/%s-%d.tfstate", b.Stack, time.Now().UTC().Format("20060102T150405Z"), *header.Serial)
	_, err = b.send(ctx, "writing the copy", http.MethodPut, endpoint+"/"+bucket+"/"+name, write, state)
	return name, err
}

// target returns the object that `tofu init` has resolved, if it belongs to this stack.
func (b Backup) target() (endpoint, bucket, key string, err error) {
	content, err := os.ReadFile(filepath.Join(b.Root, ".terraform/terraform.tfstate"))
	if err != nil {
		return "", "", "", err
	}
	var file struct {
		Backend struct {
			Type   string
			Config struct {
				Bucket, Key string
				Endpoints   struct{ S3 string }
			}
		}
	}
	if err := json.Unmarshal(content, &file); err != nil {
		return "", "", "", err
	}
	config := file.Backend.Config
	if file.Backend.Type != "s3" || config.Key != b.Stack+"/terraform.tfstate" || config.Bucket == "" || strings.Contains(config.Bucket, "/") {
		return "", "", "", errors.New("the backend is not the directory of this stack")
	}
	if !strings.HasPrefix(config.Endpoints.S3, "https://") || strings.Count(config.Endpoints.S3, "/") != 2 {
		return "", "", "", errors.New("the backend has an invalid endpoint")
	}
	return config.Endpoints.S3, config.Bucket, config.Key, nil
}

func (b Backup) send(ctx context.Context, what, method, url string, credentials map[string]string, body []byte) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		answer, status, err := b.once(ctx, method, url, credentials, body)
		switch {
		case err == nil && status >= 200 && status < 300:
			return answer, nil
		// A repeated request finds the object that the first one wrote, although its answer was lost.
		case err == nil && status == http.StatusPreconditionFailed && attempt > 0:
			return nil, nil
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err == nil && status < 500:
			return nil, fmt.Errorf("%s: HTTP %d", what, status)
		case attempt == len(b.Wait) && err != nil:
			return nil, fmt.Errorf("%s: no answer", what)
		case attempt == len(b.Wait):
			return nil, fmt.Errorf("%s: HTTP %d", what, status)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(b.Wait[attempt]):
		}
	}
}

func (b Backup) once(ctx context.Context, method, url string, credentials map[string]string, body []byte) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(string(body)))
	if err != nil {
		return nil, 0, err
	}
	hash := sha256.Sum256(body)
	digest := hex.EncodeToString(hash[:])
	request.Header.Set("X-Amz-Content-Sha256", digest)
	if method == http.MethodPut {
		// A copy never replaces another one.
		request.Header.Set("If-None-Match", "*")
	}
	if err := v4.NewSigner().SignHTTP(ctx, aws.Credentials{AccessKeyID: credentials["AWS_ACCESS_KEY_ID"], SecretAccessKey: credentials["AWS_SECRET_ACCESS_KEY"],
		SessionToken: credentials["AWS_SESSION_TOKEN"]}, request, digest, "s3", "auto", time.Now()); err != nil {
		return nil, 0, err
	}
	client := http.Client{Transport: b.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	return answer, response.StatusCode, err
}

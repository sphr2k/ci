// Package attest signs statements about published artifacts as the running GitHub job. It uses GitHub's signing authority
// with a timestamp, so nothing is written to a public log.
package attest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/sigstore/sigstore-go/pkg/sign"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/sphr2k/ci/evidence"
)

// Provenance is the predicate type that says which run has built an artifact.
const Provenance = "https://slsa.dev/provenance/v1"

const (
	github   = "https://github.com/"
	audience = "sigstore"
	retries  = 3
)

// Signer signs for one job. The job needs id-token: write.
type Signer struct {
	// Token requests the job's GitHub token for an audience.
	Token func(ctx context.Context, audience string) (string, error)
	// Transport is http.DefaultTransport if nil.
	Transport http.RoundTripper
}

// Job is what GitHub says about the running job. The signing authority puts the same facts into the certificate.
type Job struct {
	Repository  string `json:"repository"`
	Ref         string `json:"ref"`
	Commit      string `json:"sha"`
	Event       string `json:"event_name"`
	Workflow    string `json:"workflow_ref"`
	JobWorkflow string `json:"job_workflow_ref"`
	JobRevision string `json:"job_workflow_sha"`
	Runner      string `json:"runner_environment"`
	Run         string `json:"run_id"`
	Attempt     string `json:"run_attempt"`

	RepositoryID string `json:"repository_id"`
	OwnerID      string `json:"repository_owner_id"`
}

// Invocation is the address of the run attempt.
func (j Job) Invocation() string {
	return github + j.Repository + "/actions/runs/" + j.Run + "/attempts/" + j.Attempt
}

// Job reads the job's own token. It does not check the token's signature: the token comes straight from GitHub, and the
// signing authority checks it.
func (s Signer) Job(ctx context.Context) (Job, error) {
	_, job, err := s.token(ctx)
	return job, err
}

func (s Signer) token(ctx context.Context) (string, Job, error) {
	var job Job
	token, err := s.Token(ctx, audience)
	if err != nil {
		return "", job, err
	}
	// Errors never contain the token.
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", job, errors.New("GitHub returned an unexpected identity token")
	}
	claims, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(claims, &job) != nil {
		return "", job, errors.New("GitHub returned an unexpected identity token")
	}
	if job.Repository == "" || job.Ref == "" || job.Commit == "" || job.Workflow == "" || job.JobWorkflow == "" || job.Run == "" || job.Attempt == "" {
		return "", job, errors.New("the identity token does not describe a job")
	}
	return token, job, nil
}

type statement struct {
	Type          string     `json:"_type"`
	Subject       []resource `json:"subject"`
	PredicateType string     `json:"predicateType"`
	Predicate     any        `json:"predicate"`
}

type resource struct {
	Name   string            `json:"name,omitempty"`
	URI    string            `json:"uri,omitempty"`
	Digest map[string]string `json:"digest"`
}

// Sign returns the Sigstore bundle of a statement about one subject. Without a predicate, it is the provenance of this job.
func (s Signer) Sign(ctx context.Context, subject evidence.Subject, predicateType string, predicate any) ([]byte, error) {
	if (predicateType == Provenance) != (predicate == nil) {
		return nil, errors.New("only the provenance has a given predicate")
	}
	if len(subject.SHA256) != 64 || subject.Name == "" {
		return nil, errors.New("a statement needs a subject")
	}
	token, job, err := s.token(ctx)
	if err != nil {
		return nil, err
	}
	if predicate == nil {
		predicate = job.provenance()
	}
	payload, err := json.Marshal(statement{"https://in-toto.io/Statement/v1",
		[]resource{{Name: subject.Name, Digest: map[string]string{"sha256": subject.SHA256}}}, predicateType, predicate})
	if err != nil {
		return nil, err
	}
	key, err := sign.NewEphemeralKeypair(nil)
	if err != nil {
		return nil, err
	}
	bundle, err := sign.Bundle(&sign.DSSEData{Data: payload, PayloadType: "application/vnd.in-toto+json"}, key, sign.BundleOptions{
		Context:                    ctx,
		CertificateProvider:        sign.NewFulcio(&sign.FulcioOptions{BaseURL: "https://fulcio.githubapp.com", Retries: retries, Transport: s.Transport}),
		CertificateProviderOptions: &sign.CertificateProviderOptions{IDToken: token},
		TimestampAuthorities: []*sign.TimestampAuthority{sign.NewTimestampAuthority(&sign.TimestampAuthorityOptions{
			URL: "https://timestamp.githubapp.com/api/v1/timestamp", Retries: retries, Transport: s.Transport})},
	})
	if err != nil {
		return nil, fmt.Errorf("signing %s: %w", predicateType, err)
	}
	return protojson.Marshal(bundle)
}

// provenance has the fields of actions/attest, which signed all earlier releases.
func (j Job) provenance() any {
	path, _, _ := strings.Cut(strings.TrimPrefix(j.Workflow, j.Repository+"/"), "@")
	source := github + j.Repository
	type object = map[string]any
	return object{
		"buildDefinition": object{
			"buildType":          "https://actions.github.io/buildtypes/workflow/v1",
			"externalParameters": object{"workflow": object{"ref": j.Ref, "repository": source, "path": path}},
			"internalParameters": object{"github": object{"event_name": j.Event, "repository_id": j.RepositoryID,
				"repository_owner_id": j.OwnerID, "runner_environment": j.Runner}},
			"resolvedDependencies": []resource{{URI: "git+" + source + "@" + j.Ref, Digest: map[string]string{"gitCommit": j.Commit}}},
		},
		"runDetails": object{"builder": object{"id": github + j.JobWorkflow}, "metadata": object{"invocationId": j.Invocation()}},
	}
}

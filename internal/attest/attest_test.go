package attest_test

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"

	"github.com/sphr2k/ci/evidence"
	"github.com/sphr2k/ci/internal/attest"
)

type offline struct{ t *testing.T }

func (o offline) RoundTrip(r *http.Request) (*http.Response, error) {
	o.t.Errorf("asked %s", r.URL)
	return nil, http.ErrHandlerTimeout
}

const claims = `{"repository":"a/b","ref":"refs/heads/main","sha":"c","workflow_ref":"a/b/.github/workflows/ci.yml@refs/heads/main",
	"job_workflow_ref":"x/y/.github/workflows/build.yml@refs/heads/main","run_id":"1","run_attempt":"2","iss":"https://token.actions.githubusercontent.com","sub":"repo:a/b"}`

func token(payload string) func(context.Context, string) (string, error) {
	return func(_ context.Context, audience string) (string, error) {
		if audience != "sigstore" {
			return "", http.ErrNotSupported
		}
		return "e30." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".c2ln", nil
	}
}

func TestJob(t *testing.T) {
	job, err := attest.Signer{Token: token(claims)}.Job(t.Context())
	if err != nil || job.Invocation() != "https://github.com/a/b/actions/runs/1/attempts/2" {
		t.Errorf("got %+v, %v", job, err)
	}
	for _, payload := range []string{"{}", "no JSON", strings.Replace(claims, `"sha":"c"`, `"sha":""`, 1)} {
		if _, err := (attest.Signer{Token: token(payload)}).Job(t.Context()); err == nil {
			t.Errorf("accepted %s", payload)
		}
	}
}

func TestSignRefusesAnIncompleteStatement(t *testing.T) {
	signer := attest.Signer{Token: token(claims), Transport: offline{t}}
	subject := evidence.Subject{Name: "ghcr.io/a/b", SHA256: strings.Repeat("0", 64)}
	for name, call := range map[string]func() ([]byte, error){
		"own provenance": func() ([]byte, error) { return signer.Sign(t.Context(), subject, attest.Provenance, map[string]any{}) },
		"no predicate":   func() ([]byte, error) { return signer.Sign(t.Context(), subject, "https://example.com", nil) },
		"no name": func() ([]byte, error) {
			return signer.Sign(t.Context(), evidence.Subject{SHA256: subject.SHA256}, attest.Provenance, nil)
		},
		"prefixed digest": func() ([]byte, error) {
			return signer.Sign(t.Context(), evidence.Subject{Name: "a", SHA256: "sha256:0"}, attest.Provenance, nil)
		},
	} {
		if _, err := call(); err == nil {
			t.Errorf("%s: signed", name)
		}
	}
}

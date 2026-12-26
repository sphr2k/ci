package proof

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	server "github.com/google/go-containerregistry/pkg/registry"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/sphr2k/ci/evidence"
	"github.com/sphr2k/ci/internal/attest"
	"github.com/sphr2k/ci/internal/attest/attesttest"
	"github.com/sphr2k/ci/internal/record"
	"github.com/sphr2k/ci/internal/registry"
)

type handler struct{ http.Handler }

func (h handler) RoundTrip(r *http.Request) (*http.Response, error) {
	answer := httptest.NewRecorder()
	h.ServeHTTP(answer, r)
	response := answer.Result()
	response.Request = r
	return response, nil
}

// job is the run that a release names as its signer.
func job(release record.Release, ref string) attest.Job {
	return attest.Job{Repository: release.Repository, Ref: main, Commit: release.Source, Event: "push", Runner: "github-hosted",
		Workflow: release.Repository + "/.github/workflows/ci.yml@" + main, JobWorkflow: release.Signer.Workflow + "@" + ref, JobRevision: release.Signer.Revision,
		Run: release.Signer.Run.ID, Attempt: release.Signer.Run.Attempt, RepositoryID: "1", OwnerID: "2"}
}

// signing has an empty registry that holds only the record of the release.
func signing(t *testing.T, release record.Release, by attest.Job) (Issuer, *registry.Client) {
	t.Helper()
	network := attesttest.New(t, by, handler{server.New(server.Logger(log.New(io.Discard, "", 0)))})
	login := auth.StaticCredential("ghcr.io", auth.EmptyCredential)
	store := registry.Connect(network, login)
	content, err := release.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PushRecord(t.Context(), record.Location(release.Repository), "record", content); err != nil {
		t.Fatal(err)
	}
	checker := Checker{Client: evidence.Client{Transport: network}, Trust: network.Trust(), Approved: func(context.Context, string) error { return nil }}
	result := NewIssuer(checker, attest.Signer{Token: network.Token, Transport: network}, store)
	result.wait = []time.Duration{0, 0, 0}
	return result, store
}

func bundles(t *testing.T, i Issuer, release record.Release, digest string) int {
	t.Helper()
	image, err := i.Client.Open(record.Location(release.Repository) + "@" + digest)
	if err != nil {
		t.Fatal(err)
	}
	found, err := image.Bundles(t.Context())
	if err != nil && !errors.Is(err, evidence.SignatureMissing) {
		t.Fatal(err)
	}
	return len(found)
}

func TestASignedRecordIsAccepted(t *testing.T) {
	for name, repository := range map[string]string{provider: "sphr2k/platform", data: "sphr2k/mcp"} {
		release, digest := load(t, name, repository)
		// The caller names the workflow at main or at the commit.
		for _, ref := range []string{main, release.Signer.Revision} {
			i, _ := signing(t, release, job(release, ref))
			if err := i.VerifyRecord(t.Context(), release, digest); !errors.Is(err, evidence.SignatureMissing) {
				t.Fatalf("%s: before the signature: %v", name, err)
			}
			if err := i.SignRecord(t.Context(), release, digest); err != nil {
				t.Errorf("%s at %s: %v", name, ref, err)
				continue
			}
			if err := i.VerifyRecord(t.Context(), release, digest); err != nil {
				t.Errorf("%s at %s: %v", name, ref, err)
			}
			// Evidence of a later run does not replace the first one.
			if err := i.SignRecord(t.Context(), release, digest); err != nil || bundles(t, i, release, digest) != 2 {
				t.Errorf("%s: signed again: %v", name, err)
			}
		}
	}
}

func TestAnotherJobSignsNothing(t *testing.T) {
	release, digest := load(t, provider, "sphr2k/platform")
	for name, change := range map[string]func(j *attest.Job){
		"repository":   func(j *attest.Job) { j.Repository = "sphr2k/other" },
		"branch":       func(j *attest.Job) { j.Ref = "refs/heads/other" },
		"commit":       func(j *attest.Job) { j.Commit = release.Signer.Revision },
		"workflow":     func(j *attest.Job) { j.JobWorkflow = record.GoImage + "@" + main },
		"revision":     func(j *attest.Job) { j.JobRevision = release.Source },
		"run":          func(j *attest.Job) { j.Run += "1" },
		"attempt":      func(j *attest.Job) { j.Attempt += "1" },
		"runner":       func(j *attest.Job) { j.Runner = "self-hosted" },
		"empty claims": func(j *attest.Job) { *j = attest.Job{} },
	} {
		by := job(release, main)
		change(&by)
		i, _ := signing(t, release, by)
		if err := i.SignRecord(t.Context(), release, digest); err == nil || bundles(t, i, release, digest) != 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAnOutageOfTheAuthorityIsAnError(t *testing.T) {
	release, digest := load(t, provider, "sphr2k/platform")
	i, _ := signing(t, release, job(release, main))
	i.Signer.Token = func(context.Context, string) (string, error) { return "", errors.New("no token") }
	if err := i.SignRecord(t.Context(), release, digest); err == nil || bundles(t, i, release, digest) != 0 {
		t.Errorf("without a token: %v", err)
	}
	i, _ = signing(t, release, job(release, main))
	i.Signer.Token = func(context.Context, string) (string, error) { return "secret-token", nil }
	if err := i.SignRecord(t.Context(), release, digest); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("a broken token: %v", err)
	}
}

// The statement of GitHub's own action is the reference for ours.
func TestProvenanceHasThePublishedFields(t *testing.T) {
	_, c := published(t)
	release, digest := load(t, provider, "sphr2k/platform")
	from := origin{release.Repository, release.Source, release.Signer}
	s, err := c.open(t.Context(), record.Location(release.Repository), digest)
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := c.statements(t.Context(), s, from, provenance)
	if err != nil {
		t.Fatal(err)
	}
	i, _ := signing(t, release, job(release, main))
	if err := i.SignRecord(t.Context(), release, digest); err != nil {
		t.Fatal(err)
	}
	if s, err = i.open(t.Context(), record.Location(release.Repository), digest); err != nil {
		t.Fatal(err)
	}
	ours, err := i.statements(t.Context(), s, from, provenance)
	if err != nil {
		t.Fatal(err)
	}
	same(t, theirs[0].Predicate, ours[0].Predicate)
}

func TestReceipt(t *testing.T) {
	release, _ := load(t, provider, "sphr2k/platform")
	by := job(release, main)
	by.JobWorkflow = moduleCheck + "@" + main
	i, _ := signing(t, release, by)
	if err := i.VerifyReceipt(t.Context(), by, "projects/app"); err == nil {
		t.Error("the check has not run yet")
	}
	if err := i.SignReceipt(t.Context(), by, "projects/app"); err != nil {
		t.Fatal(err)
	}
	// The jobs that ask belong to other workflows of the same run.
	asking := by
	asking.JobWorkflow = record.GoCLI + "@" + main
	if err := i.VerifyReceipt(t.Context(), asking, "projects/app"); err != nil {
		t.Error(err)
	}
	for name, change := range map[string]func(j *attest.Job, directory *string){
		"attempt":  func(j *attest.Job, _ *string) { j.Attempt = "9" },
		"run":      func(j *attest.Job, _ *string) { j.Run = "9" },
		"commit":   func(j *attest.Job, _ *string) { j.Commit = release.Signer.Revision },
		"revision": func(j *attest.Job, _ *string) { j.JobRevision = release.Source },
		"module":   func(_ *attest.Job, directory *string) { *directory = "projects/other" },
	} {
		asked, directory := asking, "projects/app"
		change(&asked, &directory)
		if err := i.VerifyReceipt(t.Context(), asked, directory); err == nil {
			t.Errorf("accepted for another %s", name)
		}
	}
	for _, directory := range []string{"", "../app", "/app", "a//b", "a:b"} {
		if err := i.SignReceipt(t.Context(), by, directory); err == nil {
			t.Errorf("signed for the directory %q", directory)
		}
	}
	// A builder cannot write its own receipt.
	other, _ := signing(t, release, asking)
	if err := other.SignReceipt(t.Context(), asking, "projects/app"); err == nil || !strings.Contains(err.Error(), "than this job") {
		t.Errorf("another workflow has signed: %v", err)
	}
	i.Approved = func(context.Context, string) error { return errors.New("not on main") }
	if err := i.VerifyReceipt(t.Context(), asking, "projects/app"); err == nil {
		t.Error("accepted a revision that is not on main")
	}
}

package proof_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	server "github.com/google/go-containerregistry/pkg/registry"
	godigest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/sphr2k/ci/evidence"
	"github.com/sphr2k/ci/internal/attest"
	"github.com/sphr2k/ci/internal/attest/attesttest"
	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/product"
	"github.com/sphr2k/ci/internal/proof"
	"github.com/sphr2k/ci/internal/registry"
	"github.com/sphr2k/ci/internal/release"
)

const (
	repository = "sphr2k/app"
	commit     = "0000000000000000000000000000000000000001"
	revision   = "00000000000000000000000000000000000000c1"
	image      = "ghcr.io/sphr2k/app"
)

// place is one repository with its registry, its GitHub releases and a signing authority. Only the network is not real.
type place struct {
	t         *testing.T
	registry  http.Handler
	authority *attesttest.Authority
	store     *registry.Client
	issuer    proof.Issuer

	main     string
	releases []release.Reservation
	tags     map[string]string
}

func (p *place) RoundTrip(r *http.Request) (*http.Response, error) {
	answer := httptest.NewRecorder()
	p.registry.ServeHTTP(answer, r)
	response := answer.Result()
	response.Request = r
	return response, nil
}

func start(t *testing.T) *place {
	p := &place{t: t, registry: server.New(server.Logger(log.New(io.Discard, "", 0))), main: commit, tags: map[string]string{}}
	p.authority = attesttest.New(t, attest.Job{}, p)
	p.store = registry.Connect(p.authority, auth.StaticCredential("ghcr.io", auth.EmptyCredential))
	checker := proof.Checker{Client: evidence.Client{Transport: p.authority}, Trust: p.authority.Trust(), Approved: func(_ context.Context, got string) error {
		if got != revision {
			return errors.New("unknown revision")
		}
		return nil
	}}
	p.issuer = proof.NewIssuer(checker, attest.Signer{Token: p.authority.Token, Transport: p.authority}, p.store)
	return p
}

// as makes the running job one of this workflow.
func (p *place) as(workflow, attempt string) attest.Job {
	p.authority.Job = attest.Job{Repository: repository, Ref: "refs/heads/main", Commit: commit, Event: "push", Runner: "github-hosted",
		Workflow: repository + "/.github/workflows/ci.yml@refs/heads/main", JobWorkflow: workflow + "@refs/heads/main", JobRevision: revision,
		Run: "7", Attempt: attempt, RepositoryID: "1", OwnerID: "2"}
	return p.authority.Job
}

func (p *place) put(repository, kind string, body []byte) string {
	digest := godigest.FromBytes(body).String()
	method, target := http.MethodPut, "https://ghcr.io/v2/"+strings.TrimPrefix(repository, "ghcr.io/")+"/manifests/"+digest
	if kind == "" {
		method, kind = http.MethodPost, "application/octet-stream"
		target = strings.Replace(target, "/manifests/", "/blobs/uploads/?digest=", 1)
	}
	request := httptest.NewRequest(method, target, strings.NewReader(string(body)))
	request.Header.Set("Content-Type", kind)
	if response, _ := p.RoundTrip(request); response.StatusCode != http.StatusCreated {
		text, _ := io.ReadAll(response.Body)
		p.t.Fatalf("%s %s: %d %s", method, target, response.StatusCode, text)
	}
	return digest
}

func encode(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (p *place) manifest(repository, artifactType, content string) string {
	layer := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: godigest.FromString(content), Size: int64(len(content))}
	p.put(repository, "", []byte(content))
	p.put(repository, "", ocispec.DescriptorEmptyJSON.Data)
	return p.put(repository, ocispec.MediaTypeImageManifest, encode(p.t, ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest, ArtifactType: artifactType, Config: ocispec.DescriptorEmptyJSON, Layers: []ocispec.Descriptor{layer}}))
}

var contents = []any{map[string]any{"name": "a", "versionInfo": "1", "externalRefs": []any{map[string]string{"referenceType": "purl", "referenceLocator": "pkg:npm/a@1"}}}}

func (p *place) tag(repository, tag string) string {
	digest, err := p.store.Resolve(p.t.Context(), repository, tag)
	if err != nil {
		p.t.Fatal(err)
	}
	return digest
}

// place is also GitHub.

func (p *place) Main(context.Context) (string, error) { return p.main, nil }

func (p *place) Ancestor(_ context.Context, older, newer string) (bool, error) {
	return older == commit && newer == p.main && older != newer, nil
}

func (p *place) Release(_ context.Context, id int64) (release.Reservation, error) {
	return p.releases[id-1], nil
}

func (p *place) Find(_ context.Context, tag string) (*release.Reservation, error) {
	for _, found := range p.releases {
		if found.Tag == tag {
			return &found, nil
		}
	}
	return nil, nil
}

func (p *place) CreateDraft(_ context.Context, draft release.Reservation) (release.Reservation, error) {
	draft.ID = int64(len(p.releases) + 1)
	p.releases = append(p.releases, draft)
	return draft, nil
}

func (p *place) Publish(_ context.Context, id int64, body string, _ bool) error {
	p.releases[id-1].Draft, p.releases[id-1].Immutable, p.releases[id-1].Body = false, true, body
	return nil
}

func (p *place) TagCommit(_ context.Context, tag string) (string, error) { return p.tags[tag], nil }

func (p *place) CreateTag(_ context.Context, tag, commit string) error {
	p.tags[tag] = commit
	return nil
}

func planned(kind product.Kind, name string, decision plan.Decision, build ...product.Target) plan.Plan {
	return plan.Plan{Repository: repository, Source: commit, Products: []plan.Product{{Name: name, Kind: kind, Build: build, Release: decision}}}
}

func (p *place) release(job attest.Job, what plan.Plan, artifacts map[string]string) (release.Result, error) {
	p.t.Helper()
	publisher := release.Publisher{Repository: job.Repository, Commit: job.Commit, Signer: proof.Identity(job), Registry: p.store, GitHub: p, Evidence: p.issuer}
	return publisher.Release(p.t.Context(), what, what.Products[0].Name, artifacts)
}

const workerType = "application/vnd.mcp-gateway.worker-build-output.v1"

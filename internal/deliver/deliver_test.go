package deliver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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
	"github.com/sphr2k/ci/internal/record"
	"github.com/sphr2k/ci/internal/registry"
	"github.com/sphr2k/ci/internal/release"
)

const (
	repository = "sphr2k/app"
	commit     = "0000000000000000000000000000000000000001"
	revision   = "00000000000000000000000000000000000000c1"
	image      = "ghcr.io/sphr2k/app"
	records    = "ghcr.io/sphr2k/app-release"
)

// place is one repository with its registry, its GitHub releases and a signing authority. Only the network is not real.
type place struct {
	t         *testing.T
	registry  http.Handler
	authority *attesttest.Authority
	store     *registry.Client
	place     Place

	main     string
	releases []release.Reservation
	tags     map[string]string
	fail     string // the write that fails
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
	p.place = Place{Registry: p.store, GitHub: p, Issuer: proof.NewIssuer(checker, p.signer(), p.store)}
	return p
}

func (p *place) signer() attest.Signer {
	return attest.Signer{Token: p.authority.Token, Transport: p.authority}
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

// sign issues the evidence of a builder.
func (p *place) sign(job attest.Job, repository, digest string, tests []string, packages any) {
	p.t.Helper()
	workflow, _, _ := strings.Cut(job.JobWorkflow, "@")
	slices.Sort(tests)
	for kind, predicate := range map[string]any{
		attest.Provenance: nil,
		"https://in-toto.io/attestation/test-result/v0.1": map[string]any{"result": "PASSED", "url": job.Invocation(), "passedTests": tests,
			"warnedTests": []string{}, "failedTests": []string{}, "configuration": []any{
				map[string]any{"uri": "git+https://github.com/" + job.Repository, "digest": map[string]string{"gitCommit": job.Commit}},
				map[string]any{"uri": workflow + "@" + job.JobRevision}}},
		"https://spdx.dev/Document/v2.3": map[string]any{"spdxVersion": "SPDX-2.3", "packages": packages},
	} {
		bundle, err := p.signer().Sign(p.t.Context(), evidence.Subject{Name: repository, SHA256: strings.TrimPrefix(digest, "sha256:")}, kind, predicate)
		if err != nil {
			p.t.Fatal(err)
		}
		if err := p.store.Attach(p.t.Context(), repository, digest, kind, bundle); err != nil {
			p.t.Fatal(err)
		}
	}
}

var contents = []any{map[string]any{"name": "a", "versionInfo": "1", "externalRefs": []any{map[string]string{"referenceType": "purl", "referenceLocator": "pkg:npm/a@1"}}}}

func (p *place) buildPackage(name, artifactType, content, attempt string) string {
	job := p.as(record.Packages, attempt)
	target := image + "/" + name
	digest := p.manifest(target, artifactType, content)
	p.sign(job, target, digest, []string{"oci-package-build"}, contents)
	return target + "@" + digest
}

func (p *place) buildImage(image, version, attempt string) string {
	job := p.as(record.GoImage, attempt)
	index := ocispec.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex,
		Annotations: map[string]string{ocispec.AnnotationVersion: version, ocispec.AnnotationRevision: commit}}
	var members []any
	for _, architecture := range []string{"amd64", "arm64"} {
		digest := p.manifest(image, "", "image for "+architecture+attempt)
		p.sign(job, image, digest, []string{"smoke-linux-" + architecture}, contents)
		index.Manifests = append(index.Manifests, ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: godigest.Digest(digest), Size: 1,
			Platform: &ocispec.Platform{OS: "linux", Architecture: architecture}})
		members = append(members, map[string]any{"name": "linux/" + architecture, "checksums": []any{
			map[string]string{"algorithm": "SHA256", "checksumValue": strings.TrimPrefix(digest, "sha256:")}}})
	}
	digest := p.put(image, ocispec.MediaTypeImageIndex, encode(p.t, index))
	p.sign(job, image, digest, []string{"check", "smoke-linux-amd64", "smoke-linux-arm64"}, members)
	return image + "@" + digest
}

func (p *place) tag(repository, tag string) string {
	digest, err := p.store.Resolve(p.t.Context(), repository, tag)
	if err != nil {
		p.t.Fatal(err)
	}
	return digest
}

// place is also GitHub.

func (p *place) write(what string) error {
	if p.fail == what {
		return errors.New(what + " failed")
	}
	return nil
}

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
	return draft, p.write("draft")
}

func (p *place) Publish(_ context.Context, id int64, body string, _ bool) error {
	if err := p.write("publish"); err != nil {
		return err
	}
	p.releases[id-1].Draft, p.releases[id-1].Immutable, p.releases[id-1].Body = false, true, body
	return nil
}

func (p *place) TagCommit(_ context.Context, tag string) (string, error) { return p.tags[tag], nil }

func (p *place) CreateTag(_ context.Context, tag, commit string) error {
	if err := p.write("git tag"); err != nil {
		return err
	}
	p.tags[tag] = commit
	return nil
}

func planned(kind product.Kind, name string, decision plan.Decision, build ...product.Target) plan.Plan {
	return plan.Plan{Repository: repository, Source: commit, Products: []plan.Product{{Name: name, Kind: kind, Build: build, Release: decision}}}
}

func (p *place) release(job attest.Job, what plan.Plan, artifacts map[string]string) (Result, error) {
	p.t.Helper()
	return Release(p.t.Context(), p.place, job, what, what.Products[0].Name, artifacts)
}

var goImage = planned(product.Go, "", plan.Decision{Action: plan.Build, Version: "v0.1.0", Tag: "v0.1.0", Notes: "- feat: a"},
	product.Target{Name: "app", Kind: "image"})

func TestGoRelease(t *testing.T) {
	p := start(t)
	built := map[string]string{"runtime": p.buildImage(image, "v0.1.0", "1")}
	got, err := p.release(p.as(record.Finalizer, "1"), goImage, built)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Result{"v0.1.0", commit, records + "@" + p.tag(records, "v0.1.0")}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if image+"@"+p.tag(image, "v0.1.0") != built["runtime"] || p.tags["v0.1.0"] != commit || p.releases[0].Draft || !strings.HasPrefix(p.releases[0].Body, "- feat: a\n") {
		t.Errorf("got %v and %+v", p.tags, p.releases)
	}
}

// The name of a product is in its tags and its record, and its images lie below the repository.
func TestReleaseOfANamedProduct(t *testing.T) {
	p := start(t)
	what := planned(product.Go, "app", plan.Decision{Action: plan.Build, Version: "v0.1.0", Tag: "app/v0.1.0"}, product.Target{Name: "app", Kind: "image"})
	built := map[string]string{"app": p.buildImage(image+"/app", "v0.1.0", "1")}
	if _, err := p.release(p.as(record.Finalizer, "1"), what, built); err != nil || p.tags["app/v0.1.0"] != commit || p.tag(records, "app-v0.1.0") == "" {
		t.Errorf("got %v, %v", p.tags, err)
	}
}

func TestAnInterruptedGoReleaseIsCompletedByANewerCommit(t *testing.T) {
	p := start(t)
	built := map[string]string{"runtime": p.buildImage(image, "v0.1.0", "1")}
	p.fail = "publish"
	if _, err := p.release(p.as(record.Finalizer, "1"), goImage, built); err == nil {
		t.Fatal("not interrupted")
	}
	p.fail, p.main = "", "0000000000000000000000000000000000000002"
	job := p.as(record.Finalizer, "1")
	job.Commit, job.Run = p.main, "8"
	recover := planned(product.Go, "", plan.Decision{Action: plan.Recover, Version: "v0.1.0", Tag: "v0.1.0", ReleaseID: 1})
	recover.Source = p.main
	got, err := p.release(job, recover, nil)
	if err != nil || got.Source != commit || got.Version != "v0.1.0" || p.releases[0].Draft {
		t.Errorf("got %+v, %v", got, err)
	}
}

const (
	workerType = "application/vnd.mcp-gateway.worker-build-output.v1"
	dataType   = "application/vnd.sphr2k.data.v1"
)

var workers = planned(product.Workers, "", plan.Decision{Action: plan.Build, Version: "v0.2.0", Tag: "v0.2.0", Notes: "- fix: b"},
	product.Target{Name: "one", Kind: "worker"}, product.Target{Name: "two", Kind: "worker"})

func TestWorkerRelease(t *testing.T) {
	p := start(t)
	built := map[string]string{"one": p.buildPackage("one", workerType, "1", "1"), "two": p.buildPackage("two", workerType, "2", "1")}
	// The first attempt stops after the promotion.
	p.fail = "git tag"
	if _, err := p.release(p.as(record.Qualifier, "1"), workers, built); err == nil {
		t.Fatal("not interrupted")
	}
	first := p.tag(records, "main")
	// All jobs run again, so the Workers are built again. The promoted ones stay the release of the commit.
	p.fail = ""
	again := map[string]string{"one": p.buildPackage("one", workerType, "1 again", "2"), "two": p.buildPackage("two", workerType, "2", "2")}
	got, err := p.release(p.as(record.Qualifier, "2"), workers, again)
	if want := (Result{"v0.2.0", commit, records + "@" + first}); err != nil || got != want {
		t.Errorf("got %+v, %v, want %+v", got, err, want)
	}
	for _, tag := range []string{"main", "v0.2.0", "sha-" + commit} {
		if p.tag(records, tag) != first {
			t.Errorf("%s is not the promoted release", tag)
		}
	}
}

func TestDataIsReleasedAgainFromTheSameCommit(t *testing.T) {
	p := start(t)
	what := planned(product.Data, "index", plan.Decision{Action: plan.Build, Channel: "index-main"}, product.Target{Name: "index", Kind: "data"})
	for _, attempt := range []string{"1", "2"} {
		built := map[string]string{"index": p.buildPackage("index", dataType, "data "+attempt, attempt)}
		got, err := p.release(p.as(record.Qualifier, attempt), what, built)
		if want := (Result{"", commit, records + "@" + p.tag(records, "index-main")}); err != nil || got != want {
			t.Errorf("got %+v, %v", got, err)
		}
	}
	if len(p.releases) != 0 || p.tag(records, "main") != "" {
		t.Error("data has no version")
	}
}

func TestNothingIsReleased(t *testing.T) {
	for name, change := range map[string]func(p *place, job *attest.Job, what *plan.Plan, built map[string]string){
		"missing artifact":    func(_ *place, _ *attest.Job, _ *plan.Plan, built map[string]string) { delete(built, "two") },
		"undeclared artifact": func(_ *place, _ *attest.Job, _ *plan.Plan, built map[string]string) { built["three"] = built["two"] },
		"without a digest":    func(_ *place, _ *attest.Job, _ *plan.Plan, built map[string]string) { built["two"] = image + "/two:v1" },
		"no evidence": func(p *place, _ *attest.Job, _ *plan.Plan, built map[string]string) {
			built["two"] = image + "/two@" + p.manifest(image+"/two", workerType, "not signed")
		},
		"evidence of another attempt": func(p *place, job *attest.Job, _ *plan.Plan, _ map[string]string) { *job = p.as(record.Qualifier, "2") },
		"another workflow":            func(p *place, job *attest.Job, _ *plan.Plan, _ map[string]string) { *job = p.as(record.Finalizer, "1") },
		"another commit":              func(_ *place, _ *attest.Job, what *plan.Plan, _ map[string]string) { what.Source = revision },
		"another repository":          func(_ *place, _ *attest.Job, what *plan.Plan, _ map[string]string) { what.Repository = "sphr2k/other" },
		"main has moved on":           func(p *place, _ *attest.Job, _ *plan.Plan, _ map[string]string) { p.main = revision },
		"nothing planned": func(_ *place, _ *attest.Job, what *plan.Plan, _ map[string]string) {
			what.Products[0].Release.Action = plan.None
		},
		"failed plan": func(_ *place, _ *attest.Job, what *plan.Plan, _ map[string]string) {
			what.Products[0].Error = "conflict"
		},
	} {
		p := start(t)
		built := map[string]string{"one": p.buildPackage("one", workerType, "1", "1"), "two": p.buildPackage("two", workerType, "2", "1")}
		what := workers
		what.Products = slices.Clone(workers.Products)
		job := p.as(record.Qualifier, "1")
		change(p, &job, &what, built)
		_, err := p.release(job, what, built)
		if err == nil || p.tag(records, "main") != "" || len(p.releases) != 0 || len(p.tags) != 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
	p := start(t)
	if _, err := Release(t.Context(), p.place, p.as(record.Qualifier, "1"), workers, "other", nil); err == nil {
		t.Error("released an unknown product")
	}
}

func TestMatch(t *testing.T) {
	builders := func(kind product.Kind, name string, artifacts []string, targets ...product.Target) string {
		built := map[string]string{}
		for _, artifact := range artifacts {
			built[artifact] = "image"
		}
		found, err := Match(plan.Product{Name: name, Kind: kind, Build: targets}, built)
		if err != nil {
			return err.Error()
		}
		var result []string
		for _, name := range slices.Sorted(maps.Keys(found)) {
			result = append(result, name+"="+found[name].Builder[strings.LastIndex(found[name].Builder, "/")+1:])
		}
		return strings.Join(result, " ")
	}
	target := func(name, kind string) product.Target { return product.Target{Name: name, Kind: kind} }
	for got, want := range map[string]string{
		builders(product.Go, "app", []string{"cli", "server"}, target("app", "cli"), target("server", "image")): "cli=go-cli.yml server=go-oci.yml",
		builders(product.Go, "", []string{"cli", "runtime"}, target("app", "cli"), target("server", "image")):   "cli=go-cli.yml runtime=go-oci.yml",
		builders(product.Go, "p", []string{"terraform-provider-p"}, target("terraform-provider-p", "provider")): "terraform-provider-p=go-tofu-provider.yml",
		builders(product.Workers, "", []string{"a", "b"}, target("a", "worker"), target("b", "image")):          "a=build-oci-packages.yml b=docker-oci.yml",
		builders(product.Images, "", []string{"x", "y"}, target("app", "bake")):                                 "x=images.yml y=images.yml",
		builders(product.Go, "", nil, target("a", "other")):                                                     `unknown kind of artifact "other"`,
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestCollect(t *testing.T) {
	directory := t.TempDir()
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("cli.json", `{"cli":"ghcr.io/a@sha256:1"}`)
	write("server.json", `{"server":"ghcr.io/b@sha256:2"}`)
	if got, err := Collect(directory); err != nil || !maps.Equal(got, map[string]string{"cli": "ghcr.io/a@sha256:1", "server": "ghcr.io/b@sha256:2"}) {
		t.Errorf("got %v, %v", got, err)
	}
	write("again.json", `{"cli":"ghcr.io/a@sha256:3"}`)
	if got, err := Collect(directory); err == nil {
		t.Errorf("chose one of two: %v", got)
	}
	write("again.json", "x")
	if got, err := Collect(directory); err == nil {
		t.Errorf("ignored a broken file: %v", got)
	}
	if got, err := Collect(""); err != nil || len(got) != 0 {
		t.Errorf("got %v, %v", got, err)
	}
}

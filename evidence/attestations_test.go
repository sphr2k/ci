package evidence

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/sphr2k/ci/evidence/evidencetest"
)

const (
	buildRun  = "https://github.com/sphr2k/platform/actions/runs/51559587350/attempts/1"
	proofRun  = "https://github.com/sphr2k/platform/actions/runs/51841513519/attempts/1"
	proofFlow = `^https://github\.com/sphr2k/ci/\.github/workflows/go-module-proof\.yml@refs/heads/main$`
)

func fileSigner(t *testing.T) Signer {
	s := githubSigner(t)
	s.Subject, s.SubjectRegExp = "", proofFlow
	return s
}

func openFile(t *testing.T, c Client) (*Image, error) {
	t.Helper()
	content := evidencetest.File(t, "file.txt")
	return c.OpenFile(t.Context(), evidencetest.FileRepository, digest.FromBytes(content), int64(len(content)))
}

func TestAttestationsOfOneAttempt(t *testing.T) {
	registry := evidencetest.New(t)
	image, err := Client{Transport: registry}.Open(evidencetest.Ref)
	if err != nil {
		t.Fatal(err)
	}
	bundles, err := image.Bundles(t.Context())
	if err != nil || len(bundles) != 2 {
		t.Fatal(len(bundles), err)
	}
	for name, invocation := range map[string]string{"this attempt": buildRun, "any attempt": ""} {
		// The approval has another signer and does not disturb.
		claims, err := image.Attestations(t.Context(), bundles, githubSigner(t), provenance, invocation)
		if err != nil || len(claims) != 1 || claims[0].RunInvocation != buildRun {
			t.Errorf("%s: %+v, %v", name, claims, err)
		}
		if want := "https://github.com/sphr2k/platform/.github/workflows/kairos-edge.yml@refs/heads/main"; claims[0].CallerWorkflow != want {
			t.Errorf("caller %q, want %q", claims[0].CallerWorkflow, want)
		}
	}
	other := githubSigner(t)
	other.Subject = "https://github.com/sphr2k/ci/other"
	for name, test := range map[string]struct {
		signer                Signer
		predicate, invocation string
		want                  Reason
	}{
		"another attempt":   {githubSigner(t), provenance, buildRun[:len(buildRun)-1] + "2", SignerMismatch},
		"another signer":    {other, provenance, buildRun, SignerMismatch},
		"another predicate": {githubSigner(t), "https://spdx.dev/Document/v2.3", buildRun, SignatureMissing},
		"no identity":       {Signer{}, provenance, buildRun, TrustUnavailable},
	} {
		if claims, err := image.Attestations(t.Context(), bundles, test.signer, test.predicate, test.invocation); !errors.Is(err, test.want) || claims != nil {
			t.Errorf("%s: %v, %v, want %v", name, claims, err, test.want)
		}
	}
}

func TestBundlesNeverReportsLessEvidence(t *testing.T) {
	read := func(change func(*evidencetest.Registry)) error {
		registry := evidencetest.New(t)
		change(registry)
		image, err := Client{Transport: registry}.Open(evidencetest.Ref)
		if err != nil {
			t.Fatal(err)
		}
		_, err = image.Bundles(t.Context())
		return err
	}
	if err := read(func(r *evidencetest.Registry) { r.Referrers = nil }); !errors.Is(err, SignatureMissing) {
		t.Error("nothing attached:", err)
	}
	if err := read(func(r *evidencetest.Registry) {
		delete(r.Content, digest.FromBytes(evidencetest.File(t, "approval-bundle.json")).String())
	}); !errors.Is(err, NotFound) {
		t.Error("one bundle is missing:", err)
	}
	if err := read(func(r *evidencetest.Registry) { r.Referrers = evidencetest.File(t, "file-referrers.json") }); !errors.Is(err, EvidenceInvalid) {
		t.Error("a bundle of another subject:", err)
	}
}

func TestFileEvidenceCoversTheBytes(t *testing.T) {
	image, err := openFile(t, Client{Transport: evidencetest.New(t)})
	if err != nil {
		t.Fatal(err)
	}
	if file := digest.FromBytes(evidencetest.File(t, "file.txt")); image.Signed() != file || image.Digest() == file {
		t.Fatalf("signed %s, manifest %s", image.Signed(), image.Digest())
	}
	bundles, err := image.Bundles(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	claims, err := image.Attestations(t.Context(), bundles, fileSigner(t), provenance, proofRun)
	if err != nil {
		t.Fatal(err)
	}
	if len(claims) != 1 || claims[0].Subjects[0].SHA256 != image.Signed().Encoded() || claims[0].SignerDigest == "" {
		t.Fatal(claims)
	}
	// The manifest around the file is not what was signed.
	wrapper, err := Client{Transport: evidencetest.New(t)}.Open(evidencetest.FileRepository + "@" + image.Digest().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrapper.Attestations(t.Context(), bundles, fileSigner(t), provenance, proofRun); !errors.Is(err, SignatureInvalid) {
		t.Fatal("accepted the manifest as the signed file:", err)
	}
}

func TestOpenFileRejectsOtherContent(t *testing.T) {
	registry := evidencetest.New(t)
	c := Client{Transport: registry}
	content := evidencetest.File(t, "file.txt")
	if _, err := c.OpenFile(t.Context(), evidencetest.FileRepository, digest.FromString("other"), 5); !errors.Is(err, NotFound) {
		t.Error("unknown file:", err)
	}
	if _, err := c.OpenFile(t.Context(), evidencetest.FileRepository, digest.FromBytes(content), 1); !errors.Is(err, EvidenceInvalid) {
		t.Error("other size:", err)
	}
	// A tag is not signed. It can point to the manifest of anything.
	registry.Tags["file-"+digest.FromString("other").Encoded()] = registry.Tags["file-"+digest.FromBytes(content).Encoded()]
	if _, err := c.OpenFile(t.Context(), evidencetest.FileRepository, digest.FromString("other"), int64(len(content))); !errors.Is(err, EvidenceInvalid) {
		t.Error("tag of another file:", err)
	}
	if _, err := c.OpenFile(t.Context(), evidencetest.FileRepository, "sha512:00", 1); err == nil {
		t.Error("accepted another algorithm")
	}
}

func TestCredentials(t *testing.T) {
	registry := evidencetest.New(t)
	registry.Login = "robot:secret"
	if _, err := openFile(t, Client{Transport: registry}); !errors.Is(err, RegistryDenied) {
		t.Fatal("anonymous access:", err)
	}
	login := func(password string) auth.CredentialFunc {
		return func(_ context.Context, host string) (auth.Credential, error) {
			if host != "ghcr.io" {
				t.Errorf("credentials for %s requested", host)
			}
			return auth.Credential{Username: "robot", Password: password}, nil
		}
	}
	if _, err := openFile(t, Client{Transport: registry, Credentials: login("wrong")}); !errors.Is(err, RegistryDenied) {
		t.Fatal("wrong password:", err)
	}
	image, err := openFile(t, Client{Transport: registry, Credentials: login("secret")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := image.Bundles(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// An unchanged artifact collects the evidence of every release.
func TestManyBundles(t *testing.T) {
	read := func(count int) ([]*Bundle, error) {
		registry := evidencetest.New(t)
		var index ocispec.Index
		if err := json.Unmarshal(registry.Referrers, &index); err != nil {
			t.Fatal(err)
		}
		found := index.Manifests
		for index.Manifests = nil; len(index.Manifests) < count; {
			index.Manifests = append(index.Manifests, found[len(index.Manifests)%len(found)])
		}
		var err error
		if registry.Referrers, err = json.Marshal(index); err != nil {
			t.Fatal(err)
		}
		image, err := Client{Transport: registry}.Open(evidencetest.Ref)
		if err != nil {
			t.Fatal(err)
		}
		return image.Bundles(t.Context())
	}
	bundles, err := read(300)
	if err != nil || len(bundles) != 300 {
		t.Fatal(len(bundles), err)
	}
	for n, b := range bundles {
		if b == nil || b.PredicateType != bundles[n%2].PredicateType {
			t.Fatalf("bundle %d is missing or in another place", n)
		}
	}
	if _, err := read(maxBundles + 1); !errors.Is(err, EvidenceInvalid) {
		t.Error("no limit:", err)
	}
}

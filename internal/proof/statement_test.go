package proof

import (
	"encoding/json"
	"strings"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/sphr2k/ci/evidence"
	"github.com/sphr2k/ci/internal/record"
)

// signed returns the real statements of the provider's index.
func signed(t *testing.T, predicateType string) ([]evidence.Claims, origin, record.Artifact) {
	t.Helper()
	_, c := published(t)
	release, _ := load(t, provider, "sphr2k/platform")
	artifact := release.Artifacts["terraform-provider-quadlet"]
	from := origin{release.Repository, artifact.Source, artifact.Signer}
	s, err := c.open(t.Context(), artifact.Repository, artifact.Digest)
	if err != nil {
		t.Fatal(err)
	}
	found, err := c.statements(t.Context(), s, from, predicateType)
	if err != nil {
		t.Fatal(err)
	}
	return found, from, artifact
}

// refuses changes one place of a statement at a time. A trusted signer could sign such a statement by mistake.
func refuses(t *testing.T, claims evidence.Claims, accept func(evidence.Claims) error, changes map[string][2]string) {
	t.Helper()
	if err := accept(claims); err != nil {
		t.Fatal(err)
	}
	// The spaces of protojson are random.
	var document any
	if err := json.Unmarshal(claims.Predicate, &document); err != nil {
		t.Fatal(err)
	}
	text, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range changes {
		if !strings.Contains(string(text), change[0]) {
			t.Errorf("%s: %q is not in %s", name, change[0], text)
			continue
		}
		claims.Predicate = []byte(strings.Replace(string(text), change[0], change[1], 1))
		if accept(claims) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestProvenance(t *testing.T) {
	found, from, _ := signed(t, provenance)
	accept := func(claims evidence.Claims) error { return checkProvenance(claims, from) }
	refuses(t, found[0], accept, map[string][2]string{
		"build type":     {"https://actions.github.io/buildtypes/workflow/v1", "https://example.com"},
		"caller":         {`"path":".github/workflows/`, `"path":".github/workflows/x`},
		"caller ref":     {`"ref":"refs/heads/main"`, `"ref":"refs/heads/other"`},
		"repository":     {`"repository":"https://github.com/sphr2k/platform"`, `"repository":"https://github.com/sphr2k/other"`},
		"commit":         {`"gitCommit":"` + from.source, `"gitCommit":"0` + from.source[1:]},
		"no source":      {`"uri":"git+https://github.com/sphr2k/platform@`, `"uri":"git+https://github.com/sphr2k/other@`},
		"builder":        {`"builder":{"id":"`, `"builder":{"id":"x`},
		"run":            {`"invocationId":"`, `"invocationId":"x`},
		"other document": {`{`, `[{`},
	})
	other := found[0]
	other.CallerWorkflow = "https://github.com/sphr2k/platform/.github/workflows/other.yml@refs/heads/main"
	if accept(other) == nil {
		t.Error("accepted a statement that differs from the certificate")
	}
}

func TestTestResult(t *testing.T) {
	found, from, _ := signed(t, testResult)
	names := []string{"smoke-linux-arm64", "check", "provider-check", "archive-validation-darwin-arm64", "smoke-linux-amd64"}
	refuses(t, found[0], func(claims evidence.Claims) error { return checkTests(claims, from, names) }, map[string][2]string{
		"result":       {`"PASSED"`, `"FAILED"`},
		"failed test":  {`"failedTests":[]`, `"failedTests":["check"]`},
		"warned test":  {`"warnedTests":[]`, `"warnedTests":["check"]`},
		"missing test": {`"check",`, ``},
		"unknown test": {`"check",`, `"check","more",`},
		"commit":       {`"gitCommit":"` + from.source, `"gitCommit":"0` + from.source[1:]},
		"repository":   {`"uri":"git+https://github.com/sphr2k/platform"`, `"uri":"git+https://github.com/sphr2k/other"`},
		"workflow":     {`go-tofu-provider.yml@`, `go-oci.yml@`},
		"run":          {`/attempts/`, `/attempts/1`},
	})
}

func TestSBOMOfAnIndex(t *testing.T) {
	found, _, artifact := signed(t, sbom)
	accept := func(claims evidence.Claims) error {
		document, err := onlySBOM([]evidence.Claims{claims})
		if err != nil {
			return err
		}
		return document.lists(artifact.Platforms)
	}
	refuses(t, found[0], accept, map[string][2]string{
		"version":  {"SPDX-2.3", "SPDX-2.2"},
		"platform": {`"name":"linux/arm64"`, `"name":"linux/riscv64"`},
		"digest":   {`"checksumValue":"`, `"checksumValue":"0`},
		"hash":     {`"algorithm":"SHA256"`, `"algorithm":"SHA1"`},
	})
	other := found[0]
	other.Predicate = []byte(strings.Replace(string(other.Predicate), "SPDXRef-Platform-0", "SPDXRef-Platform-9", 1))
	if _, err := onlySBOM([]evidence.Claims{found[0], found[0]}); err != nil {
		t.Error("the same SBOM twice:", err)
	}
	if _, err := onlySBOM([]evidence.Claims{found[0], other}); err == nil {
		t.Error("accepted two different ones")
	}
}

func TestSBOMOfContents(t *testing.T) {
	const good = `{"spdxVersion":"SPDX-2.3","packages":[{"name":"a"},{"name":"b","versionInfo":"1.0","externalRefs":[{"referenceType":"purl","referenceLocator":"pkg:npm/b@1.0"}]}]}`
	accept := func(claims evidence.Claims) error {
		document, err := onlySBOM([]evidence.Claims{claims})
		if err != nil {
			return err
		}
		return document.namesPackage()
	}
	refuses(t, evidence.Claims{Predicate: json.RawMessage(good)}, accept, map[string][2]string{
		"no version":  {`"versionInfo":"1.0"`, `"versionInfo":" "`},
		"other type":  {`"purl"`, `"cpe23Type"`},
		"no location": {`"pkg:npm/b@1.0"`, `""`},
	})
}

func TestExpectedTests(t *testing.T) {
	both := map[string]string{"linux/amd64": "a", "linux/arm64": "b"}
	for name, test := range map[string]struct {
		artifact record.Artifact
		subjects string
		index    string
	}{
		"Go image":               {record.Artifact{Digest: "i", Platforms: both, Signer: record.Signer{Workflow: record.GoImage}}, "index linux/amd64 linux/arm64", "check smoke-linux-amd64 smoke-linux-arm64"},
		"Bake image":             {record.Artifact{Digest: "i", Platforms: both, Signer: record.Signer{Workflow: record.Images}}, "index", ""},
		"package":                {record.Artifact{Digest: "i", Signer: record.Signer{Workflow: record.Packages}}, "index", "oci-package-build"},
		"image with an index":    {record.Artifact{Digest: "i", Platforms: map[string]string{"linux/amd64": "a"}, Signer: record.Signer{Workflow: record.Docker}}, "index linux/amd64", ""},
		"image without an index": {record.Artifact{Digest: "a", MediaType: ocispec.MediaTypeImageManifest, Platforms: map[string]string{"linux/amd64": "a"}, Signer: record.Signer{Workflow: record.Docker}}, "linux/amd64", ""},
		"Bake without an index":  {record.Artifact{Digest: "a", MediaType: ocispec.MediaTypeImageManifest, Platforms: map[string]string{"linux/amd64": "a"}, Signer: record.Signer{Workflow: record.Images}}, "linux/amd64", ""},
		"platform as an index":   {record.Artifact{Digest: "a", MediaType: ocispec.MediaTypeImageIndex, Platforms: map[string]string{"linux/amd64": "a"}, Signer: record.Signer{Workflow: record.Docker}}, "index linux/amd64", ""},
	} {
		c := check{artifact: test.artifact}
		if got := strings.Join(c.subjects(), " "); got != test.subjects {
			t.Errorf("%s: got subjects %q", name, got)
		}
		if got := c.expected(whole); len(got) != len(strings.Fields(test.index)) {
			t.Errorf("%s: got tests %q", name, got)
		}
	}
	if got := (check{artifact: record.Artifact{Signer: record.Signer{Workflow: record.Images}}}).expected("linux/amd64"); got != nil {
		t.Errorf("a Bake image has only a provenance, got %q", got)
	}
	c := check{artifact: record.Artifact{Signer: record.Signer{Workflow: record.GoCLI}}}
	if mac, linux := c.expected("darwin/arm64")[0], c.expected("linux/arm64")[0]; mac != "archive-validation-darwin-arm64" || linux != "smoke-linux-arm64" {
		t.Errorf("got %q and %q", mac, linux)
	}
}

func TestCertificateAndSubject(t *testing.T) {
	found, from, artifact := signed(t, sbom)
	want := evidence.Subject{Name: artifact.Repository, SHA256: strings.TrimPrefix(artifact.Digest, "sha256:")}
	if err := checkClaims(found[0], from, want); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(c *evidence.Claims){
		"workflow":        func(c *evidence.Claims) { c.Signer = strings.Replace(c.Signer, "go-tofu-provider", "go-oci", 1) },
		"workflow ref":    func(c *evidence.Claims) { c.Signer = strings.Split(c.Signer, "@")[0] + "@refs/heads/other" },
		"revision":        func(c *evidence.Claims) { c.SignerDigest = from.source },
		"run":             func(c *evidence.Claims) { c.RunInvocation += "1" },
		"repository":      func(c *evidence.Claims) { c.SourceRepository += "x" },
		"branch":          func(c *evidence.Claims) { c.SourceRef = "refs/pull/1/merge" },
		"commit":          func(c *evidence.Claims) { c.SourceDigest = from.signer.Revision },
		"runner":          func(c *evidence.Claims) { c.RunnerEnvironment = "self-hosted" },
		"no subject":      func(c *evidence.Claims) { c.Subjects = nil },
		"subject name":    func(c *evidence.Claims) { c.Subjects = []evidence.Subject{{Name: "other", SHA256: want.SHA256}} },
		"subject digest":  func(c *evidence.Claims) { c.Subjects = []evidence.Subject{{Name: want.Name, SHA256: "0"}} },
		"another subject": func(c *evidence.Claims) { c.Subjects = append([]evidence.Subject{want}, want) },
	} {
		claims := found[0]
		change(&claims)
		if checkClaims(claims, from, want) == nil {
			t.Errorf("accepted another %s", name)
		}
	}
}

// same compares two documents without the identifiers that only GitHub knows.
func same(t *testing.T, a, b []byte) {
	t.Helper()
	normal := func(text []byte) string {
		var document map[string]any
		if err := json.Unmarshal(text, &document); err != nil {
			t.Fatal(err)
		}
		internal := document["buildDefinition"].(map[string]any)["internalParameters"].(map[string]any)["github"].(map[string]any)
		for _, name := range []string{"repository_id", "repository_owner_id"} {
			if internal[name] == "" || internal[name] == nil {
				t.Errorf("%s is missing", name)
			}
			internal[name] = "id"
		}
		result, err := json.MarshalIndent(document, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		return string(result)
	}
	if one, other := normal(a), normal(b); one != other {
		t.Errorf("got\n%s\nand\n%s", one, other)
	}
}

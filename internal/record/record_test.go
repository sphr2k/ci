package record

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
)

// The files are records from the registry, unchanged. images.json is synthetic, because its repository is private.
var fixtures = map[string]struct{ repository, tag, signer string }{
	"platform-v0.13.0":        {"sphr2k/platform", "platform/v0.13.0", Finalizer},
	"platform-v0.10.0":        {"sphr2k/platform", "platform/v0.10.0", Finalizer}, // with the former fields
	"quadlet-provider-v0.1.1": {"sphr2k/platform", "quadlet-provider/v0.1.1", Finalizer},
	"neonops-v0.5.2":          {"sphr2k/neonops", "v0.5.2", Finalizer},
	"images":                  {"example/app", "v2.0.0", Images},
	"mcp-v0.4.0":              {"sphr2k/mcp", "", Qualifier},
	"stations-index":          {"sphr2k/mcp", "", Qualifier},
}

func read(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestPublishedRecordsKeepTheirBytes(t *testing.T) {
	for name, want := range fixtures {
		data := read(t, name)
		release, err := Decode(data, want.repository)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if release.Tag() != want.tag || release.Signer.Workflow != want.signer || release.Repository != want.repository {
			t.Errorf("%s: got tag %q and signer %q", name, release.Tag(), release.Signer.Workflow)
		}
		if again, err := release.Encode(); err != nil || !bytes.Equal(again, data) {
			t.Errorf("%s: the bytes change, %v", name, err)
		}
	}
}

func TestDecode(t *testing.T) {
	release, err := Decode(read(t, "platform-v0.13.0"), "sphr2k/platform")
	if err != nil {
		t.Fatal(err)
	}
	if names := slices.Sorted(maps.Keys(release.Artifacts)); !slices.Equal(names, []string{"cli", "platform-agent", "platform-operator"}) {
		t.Errorf("got %q", names)
	}
	agent := release.Artifacts["platform-agent"]
	if release.Signer.Run != (Run{"51841513519", "1"}) || agent.Signer.Run != release.Signer.Run || agent.Source != release.Source ||
		agent.Repository != "ghcr.io/sphr2k/platform/platform-agent" || len(agent.Platforms) != 2 {
		t.Errorf("got %+v and %+v", release.Signer, agent)
	}
	if release.RegistryTag() != "platform-v0.13.0" || Location("Sphr2k/Platform") != "ghcr.io/sphr2k/platform-release" {
		t.Error("unexpected place of the record")
	}
}

// edit changes a published record as JSON. A path such as artifacts/cli/digest leads to the value.
func edit(t *testing.T, data []byte, path string, value any) []byte {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(path, "/")
	target := document
	for _, part := range parts[:len(parts)-1] {
		target = target[part].(map[string]any)
	}
	if last := parts[len(parts)-1]; value == nil {
		delete(target, last)
	} else {
		target[last] = value
	}
	result, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestDecodeRefuses(t *testing.T) {
	other, foreign := strings.Repeat("e", 40), "sha256:"+strings.Repeat("e", 64)
	for _, test := range []struct {
		record, path string
		value        any
		want         string
	}{
		{"platform-v0.13.0", "schemaVersion", 3, "unknown schema"},
		{"platform-v0.13.0", "extra", "a", "unknown field"},
		{"platform-v0.13.0", "sourceRef", "refs/heads/other", "incomplete identity"},
		{"platform-v0.13.0", "sourceRevision", "main", "invalid source"},
		{"platform-v0.13.0", "version", "0.13.0", "invalid product or version"},
		{"platform-v0.13.0", "previousVersion", "", "empty previous version"},
		{"platform-v0.13.0", "breaking", nil, "incomplete identity"},
		{"platform-v0.13.0", "product", "Platform", "invalid product"},
		{"platform-v0.13.0", "recordSigner", other, "another run or revision"},
		{"platform-v0.13.0", "evidence/runAttempt", "0", "invalid revision or run"},
		{"platform-v0.13.0", "evidence/transport", "ghcr-v1", "unknown distribution"},
		{"platform-v0.13.0", "cliDistribution", "github", "unknown distribution"},
		{"platform-v0.13.0", "artifacts", map[string]any{}, "number of artifacts"},
		{"platform-v0.13.0", "artifacts/cli/signer/workflow", GoImage, "unexpected platforms"},
		{"platform-v0.13.0", "artifacts/cli/signer/workflow", "sphr2k/other/.github/workflows/go-cli.yml", "unexpected name or signer"},
		{"platform-v0.13.0", "artifacts/cli/signer/workflow", Packages, "unexpected name or signer"},
		{"platform-v0.13.0", "artifacts/cli/repository", "ghcr.io/other/platform-cli", "unexpected repository"},
		{"platform-v0.13.0", "artifacts/cli/repository", "ghcr.io/sphr2k/platform-release", "invalid repository"},
		{"platform-v0.13.0", "artifacts/cli/mediaType", manifestType, "unexpected media type"},
		{"platform-v0.13.0", "artifacts/cli/platforms", map[string]any{"linux/amd64": foreign}, "unexpected platforms"},
		{"platform-v0.13.0", "artifacts/cli/digest", "latest", "invalid repository or digest"},
		{"images", "artifacts/web/signer/workflow", GoImage, "another run or revision"},
		{"images", "artifacts/web/platforms", map[string]any{}, "unexpected platforms"},
		{"images", "artifacts/web/platforms", map[string]any{"linux": foreign}, "invalid platform"},
		{"mcp-v0.4.0", "sourceRepository", "sphr2k/other", "unexpected profile"},
		{"mcp-v0.4.0", "profile", "other", "unexpected profile"},
		{"mcp-v0.4.0", "qualification/workflow", Finalizer, "unexpected signer"},
		{"mcp-v0.4.0", "version", "v1.0.0", "unknown field"},
		{"stations-index", "artifacts/stations-index/build/transport", "other", "unknown evidence transport"},
		{"stations-index", "artifacts/stations-index/build/sourceRevision", other, "another commit"},
		{"stations-index", "artifacts/stations-index/build/signer/workflow", Qualifier, "unexpected name or signer"},
		{"stations-index", "artifacts/stations-index/platforms", map[string]any{"linux/amd64": foreign}, "unexpected platforms"},
	} {
		if _, err := Decode(edit(t, read(t, test.record), test.path, test.value), fixtures[test.record].repository); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s with %s = %v: %v, want %q", test.record, test.path, test.value, err, test.want)
		}
	}
	valid := string(read(t, "neonops-v0.5.2"))
	for name, data := range map[string]string{
		"empty": "", "no JSON": "{", "two records": valid + valid, "too large": valid + strings.Repeat(" ", MaxSize),
		"duplicate key":                 strings.Replace(valid, `"version":`, `"version": "v9.9.9", "version":`, 1),
		"duplicate key in another case": strings.Replace(valid, `"version":`, `"Version": "v9.9.9", "version":`, 1),
	} {
		if _, err := Decode([]byte(data), "sphr2k/neonops"); err == nil {
			t.Errorf("accepted a record with: %s", name)
		}
	}
	if _, err := Decode([]byte(valid), "sphr2k/other"); err == nil {
		t.Error("accepted the record of another repository")
	}
}

func TestARepeatedDigestIsRefused(t *testing.T) {
	release, err := Decode(read(t, "images"), "example/app")
	if err != nil {
		t.Fatal(err)
	}
	release.Artifacts["copy"] = release.Artifacts["web"]
	if _, err := release.Encode(); err == nil || !strings.Contains(err.Error(), "same digest") {
		t.Error(err)
	}
}

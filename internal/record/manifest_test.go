package record

import (
	"bytes"
	"strings"
	"testing"

	godigest "github.com/opencontainers/go-digest"
)

// The digests of the published records in the registry. ORAS has written their manifests.
var digests = map[string]string{
	"platform-v0.13.0":        "sha256:217fee62369bed344b10a651700f54a753b1e2d4b14688281642e6e8fd3c2f2c",
	"platform-v0.10.0":        "sha256:08d11590318a949c44555300e56f29db339554cfe3f3cd13a32c483596b458a7",
	"quadlet-provider-v0.1.1": "sha256:7807d4783dc01ec1abac7c025b6a6138f7a1be112c0fe3de3d5a876e1ffdb1a8",
	"neonops-v0.5.2":          "sha256:e49fd4deeb9249d62b507820668223de977b5c896fc32c06a2338a75721638d7",
	"mcp-v0.4.0":              "sha256:05663eaee5fa9ef82ddf9c7d6db1c21e5fdb3b32127781fbfd64a9d20a649b3c",
	"stations-index":          "sha256:2093f7db8333c220573f158e25d134b11d574f089b376c9b30f23b1379398ce7",
}

func TestDigestIsTheOneInTheRegistry(t *testing.T) {
	for name, want := range digests {
		if got, err := Digest(read(t, name)); err != nil || got != want {
			t.Errorf("%s: got %s, %v", name, got, err)
		}
	}
	for _, size := range []int{0, MaxSize + 1} {
		if _, err := Digest(make([]byte, size)); err == nil {
			t.Errorf("accepted a record of %d bytes", size)
		}
	}
}

func TestLayer(t *testing.T) {
	data := read(t, "mcp-v0.4.0")
	manifest, err := Manifest(data)
	if err != nil {
		t.Fatal(err)
	}
	layer, err := Layer(manifest, digests["mcp-v0.4.0"])
	if err != nil {
		t.Fatal(err)
	}
	if err := Content(layer, data); err != nil {
		t.Error(err)
	}
	changed := bytes.Replace(data, []byte("sphr2k"), []byte("sphr2j"), 1)
	for name, other := range map[string][]byte{"changed": changed, "shorter": data[:len(data)-1], "empty": nil} {
		if Content(layer, other) == nil {
			t.Errorf("accepted %s bytes", name)
		}
	}
	if _, err := Layer(manifest, digests["neonops-v0.5.2"]); err == nil {
		t.Error("accepted a manifest with another digest")
	}
}

func TestLayerRefusesOtherManifests(t *testing.T) {
	manifest, err := Manifest(read(t, "mcp-v0.4.0"))
	if err != nil {
		t.Fatal(err)
	}
	size := `"size":` + strings.Split(strings.Split(string(manifest), `"layers":`)[1], `"size":`)[1]
	size = size[:strings.IndexByte(size, ',')]
	layers := string(manifest)[strings.Index(string(manifest), `"layers":[`)+len(`"layers":[`):]
	layer := layers[:strings.Index(layers, `]`)]
	for name, change := range map[string][2]string{
		"schema version": {`"schemaVersion":2`, `"schemaVersion":1`},
		"media type":     {`"mediaType":"application/vnd.oci.image.manifest.v1+json"`, `"mediaType":"application/vnd.oci.image.index.v1+json"`},
		"artifact type":  {ArtifactType, "application/vnd.example.v1+json"},
		"two layers":     {layer, layer + "," + layer},
		"no layer":       {layer, ""},
		"layer type":     {`"mediaType":"application/json"`, `"mediaType":"text/plain"`},
		"file name":      {fileName, "../release.json"},
		"empty record":   {size, `"size":0`},
		"large record":   {size, `"size":99999999`},
		"layer digest":   {`"layers":[{"mediaType":"application/json","digest":"sha256:`, `"layers":[{"mediaType":"application/json","digest":"sha256:x`},
		"no JSON":        {`{"schemaVersion"`, `"schemaVersion"`},
	} {
		if strings.Count(string(manifest), change[0]) != 1 {
			t.Errorf("%s: found %d times in %s", name, strings.Count(string(manifest), change[0]), manifest)
			continue
		}
		other := []byte(strings.Replace(string(manifest), change[0], change[1], 1))
		if _, err := Layer(other, godigest.FromBytes(other).String()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

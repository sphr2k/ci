package record

import (
	"encoding/json"
	"errors"
	"fmt"

	godigest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	// ArtifactType of the manifest that carries a record.
	ArtifactType = "application/vnd.sphr2k.release.v1+json"
	fileName     = "release.json"
	mediaType    = "application/json"
	// A constant time keeps the digest the same for the same record.
	created = "1970-01-01T00:00:00Z"
)

// Manifest wraps a record for the registry. The signature covers this manifest, so its bytes are as fixed as those of the
// record: ORAS has written every published one like this.
func Manifest(data []byte) ([]byte, error) {
	if len(data) == 0 || len(data) > MaxSize {
		return nil, errors.New("invalid size of a release record")
	}
	layer := ocispec.Descriptor{MediaType: mediaType, Digest: godigest.FromBytes(data), Size: int64(len(data)),
		Annotations: map[string]string{ocispec.AnnotationTitle: fileName}}
	return json.Marshal(ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
		ArtifactType: ArtifactType, Config: ocispec.DescriptorEmptyJSON, Layers: []ocispec.Descriptor{layer},
		Annotations: map[string]string{ocispec.AnnotationCreated: created}})
}

// Digest is the digest of the record's manifest.
func Digest(data []byte) (string, error) {
	manifest, err := Manifest(data)
	return godigest.FromBytes(manifest).String(), err
}

// Layer returns the descriptor of the record in a manifest that was fetched by its digest.
func Layer(manifest []byte, digest string) (ocispec.Descriptor, error) {
	var m ocispec.Manifest
	if godigest.FromBytes(manifest).String() != digest {
		return ocispec.Descriptor{}, errors.New("the manifest of the release record has another digest")
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("manifest of the release record: %w", err)
	}
	if m.SchemaVersion != 2 || m.MediaType != ocispec.MediaTypeImageManifest || m.ArtifactType != ArtifactType || len(m.Layers) != 1 ||
		m.Layers[0].MediaType != mediaType || m.Layers[0].Annotations[ocispec.AnnotationTitle] != fileName ||
		m.Layers[0].Size <= 0 || m.Layers[0].Size > MaxSize || m.Layers[0].Digest.Validate() != nil {
		return ocispec.Descriptor{}, errors.New("unexpected manifest of a release record")
	}
	return m.Layers[0], nil
}

// Content checks the bytes of the layer.
func Content(layer ocispec.Descriptor, data []byte) error {
	if godigest.FromBytes(data) != layer.Digest {
		return errors.New("the release record has another digest than its manifest says")
	}
	return nil
}

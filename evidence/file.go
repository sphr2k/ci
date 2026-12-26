package evidence

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// FileType is the artifact type of a manifest that carries evidence for a file.
const FileType = "application/vnd.sphr2k.ci.file.v1"

// OpenFile finds the evidence of a file. A registry can attach signatures only
// to a manifest, so a file has a manifest with its bytes as the only layer, under
// the tag file-SHA256. The signature covers the bytes and not this manifest.
//
// The tag and the manifest are not signed. They only lead to the evidence.
func (c Client) OpenFile(ctx context.Context, repository string, file digest.Digest, size int64) (*Image, error) {
	if err := sha256Only(file); err != nil {
		return nil, err
	}
	found, err := c.Resolve(ctx, repository+":file-"+file.Encoded())
	if err != nil {
		return nil, err
	}
	image, err := c.Open(repository + "@" + found)
	if err != nil {
		return nil, err
	}
	raw, err := image.Manifest(ctx)
	if err != nil {
		return nil, err
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, EvidenceInvalid.wrap(err)
	}
	if m.SchemaVersion != 2 || m.ArtifactType != FileType || len(m.Layers) != 1 ||
		m.Layers[0].Digest != file || m.Layers[0].Size != size {
		return nil, EvidenceInvalid.wrap(errors.New("the manifest does not describe the file"))
	}
	image.signed = file
	return image, nil
}

// Package registry reads and writes the tags and release records of published artifacts.
package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	godigest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
	"oras.land/oras-go/v2/registry/remote/errcode"
	"oras.land/oras-go/v2/registry/remote/retry"

	"github.com/sphr2k/ci/evidence"
	"github.com/sphr2k/ci/internal/build"
	"github.com/sphr2k/ci/internal/record"
)

const (
	maxManifest = 4 << 20
	maxPackage  = 512 << 20
)

// Client works with every repository its credentials allow.
type Client struct {
	client *auth.Client
	wait   []time.Duration
}

// New signs in like docker, with the login of the job or the workstation.
func New() (*Client, error) {
	store, err := credentials.NewStoreFromDocker(credentials.StoreOptions{})
	if err != nil {
		return nil, err
	}
	return Connect(http.DefaultTransport, credentials.Credential(store), 2*time.Second, 5*time.Second, 10*time.Second), nil
}

// Connect uses the given transport and login. It waits this long before it repeats a request, see patiently.
func Connect(transport http.RoundTripper, credential auth.CredentialFunc, wait ...time.Duration) *Client {
	return &Client{
		client: &auth.Client{Client: &http.Client{Transport: retry.NewTransport(transport)}, Cache: auth.NewCache(), Credential: credential},
		wait:   wait,
	}
}

func (c *Client) repository(name string) (*remote.Repository, error) {
	repository, err := remote.NewRepository(name)
	if err != nil {
		return nil, err
	}
	if repository.Reference.Reference != "" {
		return nil, fmt.Errorf("%s: expected a repository without a tag or digest", name)
	}
	repository.Client = c.client
	return repository, nil
}

// Resolve returns the digest behind a tag. It is empty only if the registry says that there is no such tag.
func (c *Client) Resolve(ctx context.Context, repository, tag string) (string, error) {
	remote, err := c.repository(repository)
	if err != nil {
		return "", err
	}
	found, err := remote.Resolve(ctx, tag)
	if errors.Is(err, errdef.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return found.Digest.String(), nil
}

// Tag points a tag to a digest of the same repository.
func (c *Client) Tag(ctx context.Context, repository, digest, tag string) error {
	remote, err := c.repository(repository)
	if err != nil {
		return err
	}
	raw, found, err := c.manifest(ctx, remote, digest)
	if err != nil {
		return err
	}
	return remote.PushReference(ctx, found, bytes.NewReader(raw), tag)
}

// Await waits until the registry shows a tag that points to this digest, and fails if it does not. GHCR can take some seconds
// until it shows a tag that it has just stored or moved.
func (c *Client) Await(ctx context.Context, repository, digest, tag string) error {
	for i := 0; ; i++ {
		found, err := c.Resolve(ctx, repository, tag)
		switch {
		case err != nil:
			return fmt.Errorf("%s:%s: %w", repository, tag, err)
		case found == digest:
			return nil
		case i == len(c.wait) && found == "":
			return fmt.Errorf("%s:%s is missing", repository, tag)
		case i == len(c.wait):
			return fmt.Errorf("%s:%s belongs to another digest", repository, tag)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.wait[i]):
		}
	}
}

// Describe returns the media type of an artifact and the digests of its platforms. An image for one platform can have no
// index: it is its own platform. Other artifacts have none.
func (c *Client) Describe(ctx context.Context, repository, digest string) (string, map[string]string, error) {
	remote, err := c.repository(repository)
	if err != nil {
		return "", nil, err
	}
	raw, _, err := c.manifest(ctx, remote, digest)
	if err != nil {
		return "", nil, err
	}
	var index ocispec.Index
	if err := json.Unmarshal(raw, &index); err != nil {
		return "", nil, err
	}
	if index.MediaType != ocispec.MediaTypeImageIndex {
		platforms, err := c.platform(ctx, remote, digest, raw)
		return index.MediaType, platforms, err
	}
	platforms := map[string]string{}
	for _, entry := range index.Manifests {
		if entry.Platform == nil {
			return "", nil, fmt.Errorf("%s has an entry without a platform", digest)
		}
		platforms[entry.Platform.OS+"/"+entry.Platform.Architecture] = entry.Digest.String()
	}
	if len(platforms) != len(index.Manifests) {
		return "", nil, fmt.Errorf("%s has several entries for a platform", digest)
	}
	return index.MediaType, platforms, nil
}

// platform reads the configuration of an image without an index.
func (c *Client) platform(ctx context.Context, remote *remote.Repository, digest string, raw []byte) (map[string]string, error) {
	var manifest ocispec.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, err
	}
	if manifest.Config.MediaType != ocispec.MediaTypeImageConfig || manifest.ArtifactType != "" {
		return nil, nil
	}
	if manifest.Config.Size > maxManifest {
		return nil, fmt.Errorf("configuration of %s: %w", digest, errdef.ErrSizeExceedsLimit)
	}
	body, err := remote.Blobs().Fetch(ctx, manifest.Config)
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	text, err := content.ReadAll(body, manifest.Config)
	if err != nil {
		return nil, err
	}
	var image ocispec.Platform
	if err := json.Unmarshal(text, &image); err != nil {
		return nil, err
	}
	if image.OS == "" || image.Architecture == "" {
		return nil, fmt.Errorf("the image %s names no platform", digest)
	}
	return map[string]string{image.OS + "/" + image.Architecture: digest}, nil
}

// PushIndex stores an index with one image that the repository already has, without a tag. Evidence belongs to an index, and
// a build for a single platform has none. The same image always gives the same digest.
func (c *Client) PushIndex(ctx context.Context, repository, digest, platform string) (string, error) {
	remote, err := c.repository(repository)
	if err != nil {
		return "", err
	}
	_, found, err := c.manifest(ctx, remote, digest)
	if err != nil {
		return "", err
	}
	if found.MediaType != ocispec.MediaTypeImageManifest {
		return "", fmt.Errorf("%s is no image, but %s", digest, found.MediaType)
	}
	goos, goarch, _ := strings.Cut(platform, "/")
	raw, err := json.Marshal(ocispec.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{{MediaType: found.MediaType, Digest: found.Digest, Size: found.Size, Platform: &ocispec.Platform{Architecture: goarch, OS: goos}}}})
	if err != nil {
		return "", err
	}
	root := content.NewDescriptorFromBytes(ocispec.MediaTypeImageIndex, raw)
	return root.Digest.String(), c.patiently(ctx, func() error { return remote.Push(ctx, root, bytes.NewReader(raw)) })
}

// manifest reads a manifest by its digest. Whoever names a digest has seen it, so a missing one is tried again.
func (c *Client) manifest(ctx context.Context, remote *remote.Repository, digest string) (raw []byte, found ocispec.Descriptor, err error) {
	if err := godigest.Digest(digest).Validate(); err != nil {
		return nil, found, fmt.Errorf("%q: %w", digest, err)
	}
	err = c.patiently(ctx, func() error {
		var body io.ReadCloser
		if found, body, err = remote.Manifests().FetchReference(ctx, digest); err != nil {
			return err
		}
		defer func() { _ = body.Close() }()
		if found.Size > maxManifest {
			return fmt.Errorf("%s: %w", digest, errdef.ErrSizeExceedsLimit)
		}
		raw, err = content.ReadAll(body, found)
		return err
	})
	return raw, found, err
}

// patiently repeats a request while GHCR answers "not found". It can take some seconds until it shows what it has just
// stored.
func (c *Client) patiently(ctx context.Context, request func() error) error {
	for _, wait := range c.wait {
		if err := request(); !missing(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	return request()
}

// PushRecord stores a release record under a tag.
func (c *Client) PushRecord(ctx context.Context, repository, tag string, data []byte) error {
	remote, err := c.repository(repository)
	if err != nil {
		return err
	}
	raw, err := record.Manifest(data)
	if err != nil {
		return err
	}
	layer, err := record.Layer(raw, godigest.FromBytes(raw).String())
	if err != nil {
		return err
	}
	return c.store(ctx, remote, map[*ocispec.Descriptor][]byte{&ocispec.DescriptorEmptyJSON: ocispec.DescriptorEmptyJSON.Data, &layer: data}, func() error {
		return remote.PushReference(ctx, content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, raw), bytes.NewReader(raw), tag)
	})
}

// missing also covers writes. For them, oras-go returns the plain answer of the registry.
func missing(err error) bool {
	answer, ok := errors.AsType[*errcode.ErrorResponse](err)
	return errors.Is(err, errdef.ErrNotFound) || ok && answer.StatusCode == http.StatusNotFound
}

// PullRecord returns the bytes of a release record. It does not check who has signed them.
func (c *Client) PullRecord(ctx context.Context, repository, digest string) ([]byte, error) {
	remote, err := c.repository(repository)
	if err != nil {
		return nil, err
	}
	raw, _, err := c.manifest(ctx, remote, digest)
	if err != nil {
		return nil, err
	}
	layer, err := record.Layer(raw, digest)
	if err != nil {
		return nil, err
	}
	body, err := remote.Blobs().Fetch(ctx, layer)
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(io.LimitReader(body, record.MaxSize+1))
	if err != nil {
		return nil, err
	}
	return data, record.Content(layer, data)
}

// Attach stores a Sigstore bundle next to the artifact with this digest. Nothing may attach to the same digest at the same
// time: GHCR has no API for attachments, so the list of them is a tag that is read and written again.
func (c *Client) Attach(ctx context.Context, repository, digest, predicateType string, bundle []byte) error {
	remote, err := c.repository(repository)
	if err != nil {
		return err
	}
	// GHCR cannot delete the earlier list.
	remote.SkipReferrersGC = true
	_, subject, err := c.manifest(ctx, remote, digest)
	if err != nil {
		return err
	}
	layer := content.NewDescriptorFromBytes(evidence.BundleType, bundle)
	layer.Annotations = map[string]string{ocispec.AnnotationTitle: "bundle.json"}
	raw, err := json.Marshal(ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
		ArtifactType: evidence.BundleType, Config: ocispec.DescriptorEmptyJSON, Layers: []ocispec.Descriptor{layer},
		Subject: &ocispec.Descriptor{MediaType: subject.MediaType, Digest: subject.Digest, Size: subject.Size},
		Annotations: map[string]string{ocispec.AnnotationCreated: time.Now().UTC().Format(time.RFC3339),
			"dev.sigstore.bundle.content": "dsse-envelope", "dev.sigstore.bundle.predicateType": predicateType}})
	if err != nil {
		return err
	}
	return c.store(ctx, remote, map[*ocispec.Descriptor][]byte{&ocispec.DescriptorEmptyJSON: ocispec.DescriptorEmptyJSON.Data, &layer: bundle}, func() error {
		return remote.Push(ctx, content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, raw), bytes.NewReader(raw))
	})
}

// store uploads the parts of a manifest and then the manifest. What was stored stays, so another attempt completes the same
// digest.
func (c *Client) store(ctx context.Context, remote *remote.Repository, parts map[*ocispec.Descriptor][]byte, finish func() error) error {
	return c.patiently(ctx, func() error {
		for descriptor, data := range parts {
			stored, err := remote.Blobs().Exists(ctx, *descriptor)
			if err != nil {
				return err
			}
			if !stored {
				if err := remote.Blobs().Push(ctx, *descriptor, bytes.NewReader(data)); err != nil {
					return err
				}
			}
		}
		return finish()
	})
}

// PushFile stores the content of a file, so that evidence can be attached to it, and returns the digest of its manifest. A
// registry attaches evidence only to a manifest. The same file always has the same one, which keeps earlier evidence.
func (c *Client) PushFile(ctx context.Context, repository, path string) (string, error) {
	remote, err := c.repository(repository)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	layer := content.NewDescriptorFromBytes("application/octet-stream", data)
	raw, err := fileManifest(layer)
	if err != nil {
		return "", err
	}
	want, tag := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, raw), "file-"+layer.Digest.Encoded()
	found, err := c.Resolve(ctx, repository, tag)
	if err != nil || found == want.Digest.String() {
		return found, err
	}
	if found != "" {
		return "", fmt.Errorf("%s:%s belongs to another manifest", repository, tag)
	}
	return want.Digest.String(), c.store(ctx, remote, map[*ocispec.Descriptor][]byte{&ocispec.DescriptorEmptyJSON: ocispec.DescriptorEmptyJSON.Data, &layer: data}, func() error {
		return remote.PushReference(ctx, want, bytes.NewReader(raw), tag)
	})
}

func fileManifest(layer ocispec.Descriptor) ([]byte, error) {
	layer.Annotations = map[string]string{ocispec.AnnotationTitle: "payload"}
	return json.Marshal(ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
		ArtifactType: evidence.FileType, Config: ocispec.DescriptorEmptyJSON, Layers: []ocispec.Descriptor{layer},
		Annotations: map[string]string{ocispec.AnnotationCreated: "1970-01-01T00:00:00Z"}})
}

// Download writes a blob to a file and checks its digest.
func (c *Client) Download(ctx context.Context, repository string, blob ocispec.Descriptor, path string) error {
	remote, err := c.repository(repository)
	if err != nil {
		return err
	}
	body, err := remote.Blobs().Fetch(ctx, blob)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	data, err := content.ReadAll(body, blob)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// PushFiles stores an index with one file for each platform, without a tag. The same files always give the same digest.
func (c *Client) PushFiles(ctx context.Context, repository string, index build.Index) (string, error) {
	remote, err := c.repository(repository)
	if err != nil {
		return "", err
	}
	document := ocispec.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex, ArtifactType: index.Type,
		Annotations: map[string]string{ocispec.AnnotationVersion: index.Version, ocispec.AnnotationRevision: index.Commit}}
	for _, platform := range slices.Sorted(maps.Keys(index.Files)) {
		child, err := c.pushPlatform(ctx, remote, platform, index)
		if err != nil {
			return "", fmt.Errorf("%s: %w", platform, err)
		}
		document.Manifests = append(document.Manifests, child)
	}
	raw, err := json.Marshal(document)
	if err != nil {
		return "", err
	}
	root := content.NewDescriptorFromBytes(ocispec.MediaTypeImageIndex, raw)
	return root.Digest.String(), c.patiently(ctx, func() error { return remote.Push(ctx, root, bytes.NewReader(raw)) })
}

func (c *Client) pushPlatform(ctx context.Context, remote *remote.Repository, platform string, index build.Index) (ocispec.Descriptor, error) {
	goos, goarch, _ := strings.Cut(platform, "/")
	described := &ocispec.Platform{Architecture: goarch, OS: goos}
	setting, err := json.Marshal(described)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	data, err := os.ReadFile(index.Files[platform])
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	config, layer := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, setting), content.NewDescriptorFromBytes(index.MediaType, data)
	layer.Annotations = map[string]string{ocispec.AnnotationTitle: filepath.Base(index.Files[platform])}
	raw, err := json.Marshal(ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
		ArtifactType: index.FileType, Config: config, Layers: []ocispec.Descriptor{layer},
		Annotations: map[string]string{ocispec.AnnotationCreated: "1970-01-01T00:00:00Z"}})
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	manifest := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, raw)
	if err := c.store(ctx, remote, map[*ocispec.Descriptor][]byte{&config: setting, &layer: data}, func() error {
		return remote.Push(ctx, manifest, bytes.NewReader(raw))
	}); err != nil {
		return ocispec.Descriptor{}, err
	}
	manifest.Platform, manifest.ArtifactType = described, index.FileType
	return manifest, nil
}

// PullPackage returns the archive of an opaque package, see PushPackage. Its bytes fit the digest.
func (c *Client) PullPackage(ctx context.Context, repository, digest, artifactType string) ([]byte, error) {
	remote, err := c.repository(repository)
	if err != nil {
		return nil, err
	}
	raw, _, err := c.manifest(ctx, remote, digest)
	if err != nil {
		return nil, err
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, err
	}
	if manifest.ArtifactType != artifactType || len(manifest.Layers) != 1 ||
		manifest.Layers[0].MediaType != strings.TrimSuffix(artifactType, ".v1")+".layer.v1.tar+gzip" || manifest.Layers[0].Size > maxPackage {
		return nil, fmt.Errorf("%s is no package of the type %s", digest, artifactType)
	}
	body, err := remote.Blobs().Fetch(ctx, manifest.Layers[0])
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	return content.ReadAll(body, manifest.Layers[0])
}

// CopyImage copies one image to another registry, gives it a tag there and checks what arrived.
func (c *Client) CopyImage(ctx context.Context, repository, digest string, to *Client, target, tag string) error {
	from, err := c.repository(repository)
	if err != nil {
		return err
	}
	remote, err := to.repository(target)
	if err != nil {
		return err
	}
	if _, err := oras.Copy(ctx, from, digest, remote, tag, oras.DefaultCopyOptions); err != nil {
		return err
	}
	stored, err := to.Resolve(ctx, target, tag)
	if err != nil {
		return err
	}
	if stored != digest {
		return fmt.Errorf("%s:%s is not the image that was copied", target, tag)
	}
	_, _, err = to.manifest(ctx, remote, digest)
	return err
}

// PushPackage stores one archive as an opaque package, without a tag. The same archive always gives the same digest.
func (c *Client) PushPackage(ctx context.Context, repository, artifactType, path string) (string, error) {
	remote, err := c.repository(repository)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	kind, versioned := strings.CutSuffix(artifactType, ".v1")
	if !versioned {
		return "", fmt.Errorf("unexpected artifact type %q", artifactType)
	}
	layer := content.NewDescriptorFromBytes(kind+".layer.v1.tar+gzip", data)
	layer.Annotations = map[string]string{ocispec.AnnotationTitle: filepath.Base(path)}
	raw, err := json.Marshal(ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
		ArtifactType: artifactType, Config: ocispec.DescriptorEmptyJSON, Layers: []ocispec.Descriptor{layer},
		Annotations: map[string]string{ocispec.AnnotationCreated: "1970-01-01T00:00:00Z"}})
	if err != nil {
		return "", err
	}
	manifest := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, raw)
	return manifest.Digest.String(), c.store(ctx, remote, map[*ocispec.Descriptor][]byte{&ocispec.DescriptorEmptyJSON: ocispec.DescriptorEmptyJSON.Data, &layer: data}, func() error {
		return remote.Push(ctx, manifest, bytes.NewReader(raw))
	})
}

// PushSigned stores a file and its Sigstore bundle, which is called like the file with .json, under a tag.
func (c *Client) PushSigned(ctx context.Context, repository, tag, artifactType, name string, data, bundle []byte) error {
	remote, err := c.repository(repository)
	if err != nil {
		return err
	}
	file, proof := content.NewDescriptorFromBytes("application/octet-stream", data), content.NewDescriptorFromBytes("application/json", bundle)
	file.Annotations = map[string]string{ocispec.AnnotationTitle: name}
	proof.Annotations = map[string]string{ocispec.AnnotationTitle: name + ".json"}
	raw, err := json.Marshal(ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
		ArtifactType: artifactType, Config: ocispec.DescriptorEmptyJSON, Layers: []ocispec.Descriptor{file, proof},
		Annotations: map[string]string{ocispec.AnnotationCreated: time.Now().UTC().Format(time.RFC3339)}})
	if err != nil {
		return err
	}
	return c.store(ctx, remote, map[*ocispec.Descriptor][]byte{&ocispec.DescriptorEmptyJSON: ocispec.DescriptorEmptyJSON.Data, &file: data, &proof: bundle}, func() error {
		return remote.PushReference(ctx, content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, raw), bytes.NewReader(raw), tag)
	})
}

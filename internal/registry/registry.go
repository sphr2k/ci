// Package registry reads and writes the tags and release records of published artifacts.
package registry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
	"oras.land/oras-go/v2/registry/remote/errcode"
	"oras.land/oras-go/v2/registry/remote/retry"

	"github.com/sphr2k/ci/internal/record"
)

const maxManifest = 4 << 20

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
	return with(http.DefaultTransport, credentials.Credential(store)), nil
}

func with(transport http.RoundTripper, credential auth.CredentialFunc) *Client {
	return &Client{
		client: &auth.Client{Client: &http.Client{Transport: retry.NewTransport(transport)}, Cache: auth.NewCache(), Credential: credential},
		wait:   []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second},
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
	raw, found, err := manifest(ctx, remote, digest)
	if err != nil {
		return err
	}
	return remote.PushReference(ctx, found, bytes.NewReader(raw), tag)
}

func manifest(ctx context.Context, remote *remote.Repository, digest string) ([]byte, ocispec.Descriptor, error) {
	if err := godigest.Digest(digest).Validate(); err != nil {
		return nil, ocispec.Descriptor{}, fmt.Errorf("%q: %w", digest, err)
	}
	found, body, err := remote.Manifests().FetchReference(ctx, digest)
	if err != nil {
		return nil, found, err
	}
	defer body.Close()
	if found.Size > maxManifest {
		return nil, found, fmt.Errorf("%s: %w", digest, errdef.ErrSizeExceedsLimit)
	}
	raw, err := content.ReadAll(body, found)
	return raw, found, err
}

// PushRecord stores a release record under a tag. GHCR can answer "not found" for a part that it has just stored. What was
// stored stays, so another attempt completes the same digest.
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
	push := func() error {
		for _, blob := range []struct {
			descriptor ocispec.Descriptor
			data       []byte
		}{{ocispec.DescriptorEmptyJSON, ocispec.DescriptorEmptyJSON.Data}, {layer, data}} {
			stored, err := remote.Blobs().Exists(ctx, blob.descriptor)
			if err != nil {
				return err
			}
			if !stored {
				if err := remote.Blobs().Push(ctx, blob.descriptor, bytes.NewReader(blob.data)); err != nil {
					return err
				}
			}
		}
		return remote.PushReference(ctx, content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, raw), bytes.NewReader(raw), tag)
	}
	for _, wait := range c.wait {
		if err = push(); !missing(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	return push()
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
	raw, _, err := manifest(ctx, remote, digest)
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
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, record.MaxSize+1))
	if err != nil {
		return nil, err
	}
	return data, record.Content(layer, data)
}

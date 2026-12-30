package proof

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"

	"github.com/sphr2k/ci/evidence"
	"github.com/sphr2k/ci/internal/attest"
	"github.com/sphr2k/ci/internal/record"
)

// Issuer signs as the running job, and checks what it has signed like any other reader. It is the release.Evidence of a
// publication.
type Issuer struct {
	Checker
	Signer   attest.Signer
	Registry Store
	// wait has the pauses before the evidence is read back. GHCR can take a moment to show it.
	wait []time.Duration
}

// Store is where signatures go.
type Store interface {
	record.Inspector
	// Attach stores a signature next to an artifact.
	Attach(ctx context.Context, repository, digest, predicateType string, bundle []byte) error
	// PushFile stores a file for its evidence and returns the digest of its manifest.
	PushFile(ctx context.Context, repository, path string) (string, error)
	Download(ctx context.Context, repository string, blob ocispec.Descriptor, path string) error
}

// NewIssuer returns the issuer of a job.
func NewIssuer(checker Checker, signer attest.Signer, registry Store) Issuer {
	return Issuer{checker, signer, registry, []time.Duration{0, 3 * time.Second, 10 * time.Second}}
}

// SignRecord signs the record of a release that this job has qualified.
func (i Issuer) SignRecord(ctx context.Context, release record.Release, digest string) error {
	from := origin{release.Repository, release.Source, release.Signer}
	if err := i.ours(ctx, from); err != nil {
		return err
	}
	predicateType, predicate := provenance, any(nil)
	if release.Schema == record.Continuous {
		predicateType, predicate = testResult, passed(from, components(release))
	}
	repository := record.Location(release.Repository)
	if err := i.sign(ctx, repository, digest, repository, digest, predicateType, predicate); err != nil {
		return err
	}
	return i.readBack(ctx, func() error { return i.VerifyRecord(ctx, release, digest) })
}

// sign signs a statement about a subject and attaches it to a manifest. For a file, they differ.
func (i Issuer) sign(ctx context.Context, repository, digest, name, subject, predicateType string, predicate any) error {
	bundle, err := i.Signer.Sign(ctx, evidence.Subject{Name: name, SHA256: strings.TrimPrefix(subject, "sha256:")}, predicateType, predicate)
	if err != nil {
		return err
	}
	if err := i.Registry.Attach(ctx, repository, digest, predicateType, bundle); err != nil {
		return fmt.Errorf("storing the signature: %w", err)
	}
	return nil
}

func (i Issuer) readBack(ctx context.Context, verify func() error) (err error) {
	for _, wait := range i.wait {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		if err = verify(); err == nil {
			return nil
		}
	}
	return fmt.Errorf("reading the signature back: %w", err)
}

// Identity is the reusable workflow of a job, as a release names it.
func Identity(job attest.Job) record.Signer {
	workflow, _, _ := strings.Cut(job.JobWorkflow, "@")
	return record.Signer{Workflow: workflow, Revision: job.JobRevision, Run: record.Run{ID: job.Run, Attempt: job.Attempt}}
}

// SignArtifacts vouches as the running workflow for every artifact of a release, one after the other.
func (i Issuer) SignArtifacts(ctx context.Context, release record.Release) error {
	for _, name := range slices.Sorted(maps.Keys(release.Artifacts)) {
		if err := i.signArtifact(ctx, release, name, nil); err != nil {
			return err
		}
	}
	return nil
}

// Scanner returns the SPDX 2.3 document of a source: registry:REPOSITORY@DIGEST or file:PATH.
type Scanner func(ctx context.Context, source string) (json.RawMessage, error)

// Attest signs the evidence of one artifact as the workflow that has built it. Image is REPOSITORY@DIGEST. Version is empty
// for an artifact of a channel.
func (i Issuer) Attest(ctx context.Context, name, image, version string, scan Scanner) error {
	job, err := i.Signer.Job(ctx)
	if err != nil {
		return err
	}
	builder := Identity(job)
	claim, err := record.Claim(job.Repository, job.Commit, version, builder)
	if err != nil {
		return err
	}
	if claim, err = record.Assemble(ctx, i.Registry, claim, map[string]record.Component{name: {Builder: builder.Workflow, Image: image}}); err != nil {
		return err
	}
	return i.signArtifact(ctx, claim, name, scan)
}

// signArtifact signs the evidence of one artifact that this job's workflow has built: of the artifact itself and of each
// platform. The jobs before this one have run the tests that it states.
func (i Issuer) signArtifact(ctx context.Context, release record.Release, name string, scan Scanner) error {
	artifact, found := release.Artifacts[name]
	if !found {
		return fmt.Errorf("the release has no artifact %q", name)
	}
	if err := release.Validate(); err != nil {
		return err
	}
	from := origin{release.Repository, artifact.Source, artifact.Signer}
	if err := i.ours(ctx, from); err != nil {
		return err
	}
	directory, err := os.MkdirTemp("", "attest-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(directory) }()
	c := check{i.Checker, release, artifact}
	platforms := c.subjects()
	each := func(work func(ctx context.Context, n int) error) error {
		group, ctx := errgroup.WithContext(ctx)
		group.SetLimit(parallel)
		for n, platform := range platforms {
			group.Go(func() error {
				if err := work(ctx, n); err != nil {
					return fmt.Errorf("%s, %s: %w", name, platform, err)
				}
				return nil
			})
		}
		return group.Wait()
	}
	// Nothing is signed before all platforms fit, because a signature cannot be taken back.
	prepared := make([]statements, len(platforms))
	if err := each(func(ctx context.Context, n int) (err error) {
		prepared[n], err = i.prepare(ctx, c, platforms[n], filepath.Join(directory, strconv.Itoa(n)), scan)
		return err
	}); err != nil {
		return err
	}
	if err := each(func(ctx context.Context, n int) error { return i.signAll(ctx, from, artifact.Repository, prepared[n]) }); err != nil {
		return err
	}
	return i.readBack(ctx, func() error { return i.verify(ctx, release, []string{name}) })
}

// statements are what is signed for one subject, besides its provenance.
type statements struct {
	digest string
	// tests are nil if the provenance is the only evidence.
	tests []string
	sbom  any
	// file is a file with a provenance of its own.
	file, fileDigest string
}

// prepare checks one subject and describes its contents.
func (i Issuer) prepare(ctx context.Context, c check, platform, directory string, scan Scanner) (result statements, err error) {
	repository := c.artifact.Repository
	result = statements{digest: c.artifact.Digest, tests: c.expected(platform)}
	if platform != whole {
		result.digest = c.artifact.Platforms[platform]
	}
	image, err := i.Client.Open(repository + "@" + result.digest)
	if err != nil {
		return result, err
	}
	s := subject{image: image, name: repository}
	if platform == whole && len(c.artifact.Platforms) > 0 {
		result.sbom = inventory(repository, result.digest, c.artifact.Platforms)
		return result, c.platforms(ctx, s)
	}
	manifest, err := s.manifest(ctx)
	if err != nil {
		return result, err
	}
	if err := c.checkManifest(manifest); err != nil {
		return result, err
	}
	source := "registry:" + repository + "@" + result.digest
	if _, file := archives[c.artifact.Signer.Workflow]; file {
		if err := os.Mkdir(directory, 0o700); err != nil {
			return result, err
		}
		layer := manifest.Layers[0]
		path := filepath.Join(directory, layer.Annotations[ocispec.AnnotationTitle])
		if err := i.Registry.Download(ctx, repository, layer, path); err != nil {
			return result, err
		}
		if c.artifact.Signer.Workflow == record.GoCLI {
			result.file, result.fileDigest = path, layer.Digest.String()
		}
		source = "file:" + path
	}
	if result.tests != nil {
		document, err := scan(ctx, source)
		if err != nil {
			return result, fmt.Errorf("SBOM: %w", err)
		}
		found, err := onlySBOM([]evidence.Claims{{Predicate: document}})
		if err != nil {
			return result, err
		}
		if err := found.namesPackage(); err != nil {
			return result, err
		}
		result.sbom = document
	}
	return result, nil
}

// signAll signs one statement after the other, see Attach.
func (i Issuer) signAll(ctx context.Context, from origin, repository string, s statements) error {
	if s.file != "" {
		if err := i.signFile(ctx, from.repository, s.file, s.fileDigest); err != nil {
			return err
		}
	}
	if err := i.sign(ctx, repository, s.digest, repository, s.digest, provenance, nil); err != nil || s.tests == nil {
		return err
	}
	if err := i.sign(ctx, repository, s.digest, repository, s.digest, testResult, passed(from, s.tests)); err != nil {
		return err
	}
	return i.sign(ctx, repository, s.digest, repository, s.digest, sbom, s.sbom)
}

// signFile signs the provenance of a file that is no artifact of its own.
func (i Issuer) signFile(ctx context.Context, repository, file, digest string) error {
	files := fileEvidence(repository)
	manifest, err := i.Registry.PushFile(ctx, files, file)
	if err != nil {
		return err
	}
	return i.sign(ctx, files, manifest, filepath.Base(file), digest, provenance, nil)
}

// inventory is the SPDX document of an index: its platforms.
func inventory(repository, digest string, platforms map[string]string) any {
	type object = map[string]any
	var packages, relationships []object
	for n, platform := range slices.Sorted(maps.Keys(platforms)) {
		id, child := fmt.Sprintf("SPDXRef-Platform-%d", n), platforms[platform]
		packages = append(packages, object{"SPDXID": id, "name": platform, "downloadLocation": "https://" + repository + "@" + child, "filesAnalyzed": false,
			"checksums":        []object{{"algorithm": "SHA256", "checksumValue": strings.TrimPrefix(child, "sha256:")}},
			"licenseConcluded": "NOASSERTION", "licenseDeclared": "NOASSERTION", "copyrightText": "NOASSERTION"})
		relationships = append(relationships, object{"spdxElementId": "SPDXRef-DOCUMENT", "relationshipType": "DESCRIBES", "relatedSpdxElement": id})
	}
	return object{"spdxVersion": "SPDX-2.3", "dataLicense": "CC0-1.0", "SPDXID": "SPDXRef-DOCUMENT", "name": repository + " OCI index inventory",
		"documentNamespace": "https://spdx.org/spdxdocs/ci-" + strings.TrimPrefix(digest, "sha256:"),
		"creationInfo":      object{"created": time.Now().UTC().Format(time.RFC3339), "creators": []string{"Tool: sphr2k-ci"}},
		"packages":          packages, "relationships": relationships}
}

// ours refuses to sign for another run, before anything is stored that cannot be removed.
func (i Issuer) ours(ctx context.Context, from origin) error {
	job, err := i.Signer.Job(ctx)
	if err != nil {
		return err
	}
	workflow, _, _ := strings.Cut(job.JobWorkflow, "@")
	if job.Repository != from.repository || job.Ref != main || job.Commit != from.source || job.Invocation() != from.invocation() ||
		workflow != from.signer.Workflow || job.JobRevision != from.signer.Revision || job.Runner != "github-hosted" {
		return errors.New("the release names another run, commit or workflow than this job")
	}
	return nil
}

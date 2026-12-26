// Package record describes a qualified release: which artifacts belong to it, what they were built from and who signed
// for them.
//
// Two formats are published, and both stay readable. Schema 1 belongs to a version: Go products and the images of a Bake
// file. Schema 2 belongs to a channel: Workers and scheduled data. Both become one Release here. A record is signed as
// bytes, so Encode writes exactly the format that is already published.
//
// Reading a record proves nothing. The signature has to be checked against the claimed signer, and the signer against
// the policy of the reader.
package record

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/sphr2k/ci/internal/version"
)

// MaxSize limits a record.
const MaxSize = 256 << 10

const (
	mainRef       = "refs/heads/main"
	manifestType  = "application/vnd.oci.image.manifest.v1+json"
	indexType     = "application/vnd.oci.image.index.v1+json"
	workflowRoot  = "sphr2k/ci/.github/workflows/"
	profile       = "continuous"
	transport     = "ghcr-v1"
	maxComponents = 32
	registry      = "ghcr.io/"
)

// Schema is the published format.
type Schema int

// Versioned records belong to a version, Continuous ones to a channel.
const (
	Versioned  Schema = 1
	Continuous Schema = 2
)

// Run is one attempt of a workflow run.
type Run struct{ ID, Attempt string }

// Signer is a workflow of sphr2k/ci at the commit that ran.
type Signer struct {
	Workflow, Revision string
	Run                Run
}

// Artifact is one published artifact of a release.
type Artifact struct {
	// Repository is the full name in the registry, without tag or digest.
	Repository string
	Digest     string
	MediaType  string
	// Platforms maps a platform such as linux/amd64 to its manifest. An OCI package has none.
	Platforms map[string]string
	// Source is the commit it was built from.
	Source string
	// Signer built the artifact and signed its evidence.
	Signer Signer
}

// Release is a qualified candidate, before and after its publication.
type Release struct {
	Schema Schema
	// Repository is the source repository, such as sphr2k/example.
	Repository string
	Source     string
	// Signer qualified the release and signs its record.
	Signer    Signer
	Artifacts map[string]Artifact

	// These belong to a version. Product is empty for the only product of a repository, Previous for its first release.
	Product, Version, Previous string
	Breaking                   bool

	// former keeps the constant fields of older records of schema 1, so that Encode returns their signed bytes.
	former former
}

type former struct{ cli, record, transport, qualification string }

// They named the only supported choice, and are no longer written.
var formerFields = former{"oci-only", "oci-only", transport, ""}

// linux is what a CLI had that was only started on Linux.
func (f former) linux() former {
	f.qualification = "linux"
	return f
}

// Tag is the Git tag of a version.
func (r Release) Tag() string {
	if r.Product == "" {
		return r.Version
	}
	return r.Product + "/" + r.Version
}

// RegistryTag names the record of a version. An OCI tag cannot contain the slash of a product tag.
func (r Release) RegistryTag() string { return strings.ReplaceAll(r.Tag(), "/", "-") }

// Location is the registry repository with the records of a source repository.
func Location(repository string) string { return registry + strings.ToLower(repository) + "-release" }

type evidenceJSON struct {
	Run     string `json:"runId"`
	Attempt string `json:"runAttempt"`

	Transport        string `json:"transport,omitempty"`
	CLIQualification string `json:"cliQualification,omitempty"`
}

type invocationJSON struct {
	Workflow string `json:"workflow"`
	Revision string `json:"revision"`
	Run      string `json:"runId"`
	Attempt  string `json:"runAttempt"`
}

func (i invocationJSON) signer() Signer { return Signer{i.Workflow, i.Revision, Run{i.Run, i.Attempt}} }

func (s Signer) json() invocationJSON {
	return invocationJSON{s.Workflow, s.Revision, s.Run.ID, s.Run.Attempt}
}

type versionedJSON struct {
	Schema    Schema                       `json:"schemaVersion"`
	Product   string                       `json:"product,omitempty"`
	Version   string                       `json:"version"`
	Previous  *string                      `json:"previousVersion"`
	Breaking  *bool                        `json:"breaking"`
	Source    string                       `json:"sourceRevision"`
	Ref       string                       `json:"sourceRef"`
	Signer    string                       `json:"recordSigner"`
	Evidence  evidenceJSON                 `json:"evidence"`
	Artifacts map[string]versionedArtifact `json:"artifacts"`

	CLIDistribution    string `json:"cliDistribution,omitempty"`
	RecordDistribution string `json:"recordDistribution,omitempty"`
}

type versionedArtifact struct {
	Repository string            `json:"repository"`
	Digest     string            `json:"digest"`
	MediaType  string            `json:"mediaType"`
	Platforms  map[string]string `json:"platforms"`
	Signer     struct {
		Workflow string `json:"workflow"`
		Revision string `json:"revision"`
	} `json:"signer"`
}

type continuousJSON struct {
	Schema        Schema                        `json:"schemaVersion"`
	Profile       string                        `json:"profile"`
	Repository    string                        `json:"sourceRepository"`
	Source        string                        `json:"sourceRevision"`
	Ref           string                        `json:"sourceRef"`
	Qualification invocationJSON                `json:"qualification"`
	Artifacts     map[string]continuousArtifact `json:"artifacts"`
}

type continuousArtifact struct {
	Repository string            `json:"repository"`
	Digest     string            `json:"digest"`
	MediaType  string            `json:"mediaType"`
	Platforms  map[string]string `json:"platforms,omitempty"`
	Build      struct {
		Source    string         `json:"sourceRevision"`
		Transport string         `json:"transport"`
		Signer    invocationJSON `json:"signer"`
	} `json:"build"`
}

// Decode reads a record of a source repository. It refuses unknown fields, values and formats.
func Decode(data []byte, repository string) (Release, error) {
	release, err := decode(data, repository)
	if err == nil {
		err = release.Validate()
	}
	if err != nil {
		return Release{}, fmt.Errorf("release record: %w", err)
	}
	return release, nil
}

func decode(data []byte, repository string) (Release, error) {
	if len(data) == 0 || len(data) > MaxSize {
		return Release{}, errors.New("invalid size")
	}
	if err := uniqueKeys(json.NewDecoder(bytes.NewReader(data))); err != nil {
		return Release{}, err
	}
	var header struct {
		Schema Schema `json:"schemaVersion"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return Release{}, err
	}
	switch header.Schema {
	case Versioned:
		return decodeVersioned(data, repository)
	case Continuous:
		return decodeContinuous(data, repository)
	default:
		return Release{}, fmt.Errorf("unknown schema %d", header.Schema)
	}
}

func decodeVersioned(data []byte, repository string) (Release, error) {
	var r versionedJSON
	if err := strict(data, &r); err != nil {
		return Release{}, err
	}
	if r.Ref != mainRef || r.Breaking == nil {
		return Release{}, errors.New("incomplete identity")
	}
	run := Run{r.Evidence.Run, r.Evidence.Attempt}
	release := Release{Schema: Versioned, Repository: repository, Source: r.Source, Product: r.Product, Version: r.Version,
		Breaking: *r.Breaking, Artifacts: map[string]Artifact{},
		former: former{r.CLIDistribution, r.RecordDistribution, r.Evidence.Transport, r.Evidence.CLIQualification}}
	_, cli := r.Artifacts["cli"]
	if old := release.former; old != (former{}) && old != formerFields && (!cli || old != formerFields.linux()) {
		return Release{}, errors.New("unknown distribution")
	}
	if r.Previous != nil {
		if release.Previous = *r.Previous; release.Previous == "" {
			return Release{}, errors.New("empty previous version")
		}
	}
	images := false
	for name, a := range r.Artifacts {
		images = images || a.Signer.Workflow == Images
		release.Artifacts[name] = Artifact{Repository: a.Repository, Digest: a.Digest, MediaType: a.MediaType, Platforms: a.Platforms,
			Source: r.Source, Signer: Signer{a.Signer.Workflow, a.Signer.Revision, run}}
	}
	release.Signer = Signer{versionedSigner(images), r.Signer, run}
	return release, nil
}

// versionedSigner is not part of schema 1. It follows from the builder.
func versionedSigner(images bool) string {
	if images {
		return Images
	}
	return Finalizer
}

func decodeContinuous(data []byte, repository string) (Release, error) {
	var r continuousJSON
	if err := strict(data, &r); err != nil {
		return Release{}, err
	}
	if r.Ref != mainRef || r.Profile != profile || r.Repository != repository {
		return Release{}, errors.New("unexpected profile, repository or ref")
	}
	release := Release{Schema: Continuous, Repository: repository, Source: r.Source, Signer: r.Qualification.signer(), Artifacts: map[string]Artifact{}}
	for name, a := range r.Artifacts {
		if a.Build.Transport != transport {
			return Release{}, fmt.Errorf("%s: unknown evidence transport %q", name, a.Build.Transport)
		}
		release.Artifacts[name] = Artifact{Repository: a.Repository, Digest: a.Digest, MediaType: a.MediaType, Platforms: a.Platforms,
			Source: a.Build.Source, Signer: a.Build.Signer.signer()}
	}
	return release, nil
}

// Encode writes the bytes to sign. The same release always gives the same bytes.
func (r Release) Encode() ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, fmt.Errorf("release record: %w", err)
	}
	var document any
	if r.Schema == Versioned {
		document = r.versioned()
	} else {
		document = r.continuous()
	}
	compact, err := json.Marshal(document)
	if err != nil {
		return nil, err
	}
	// Keys are sorted in the published format. Maps are, structs are not.
	var sorted any
	decoder := json.NewDecoder(bytes.NewReader(compact))
	decoder.UseNumber()
	if err := decoder.Decode(&sorted); err != nil {
		return nil, err
	}
	var text bytes.Buffer
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(sorted); err != nil {
		return nil, err
	}
	if text.Len() > MaxSize {
		return nil, errors.New("release record: too large")
	}
	return text.Bytes(), nil
}

func (r Release) versioned() versionedJSON {
	result := versionedJSON{Schema: Versioned, Product: r.Product, Version: r.Version, Breaking: &r.Breaking, Source: r.Source, Ref: mainRef,
		Signer: r.Signer.Revision, Evidence: evidenceJSON{r.Signer.Run.ID, r.Signer.Run.Attempt, r.former.transport, r.former.qualification}, Artifacts: map[string]versionedArtifact{},
		CLIDistribution: r.former.cli, RecordDistribution: r.former.record}
	if r.Previous != "" {
		result.Previous = &r.Previous
	}
	for name, a := range r.Artifacts {
		artifact := versionedArtifact{Repository: a.Repository, Digest: a.Digest, MediaType: a.MediaType, Platforms: a.Platforms}
		artifact.Signer.Workflow, artifact.Signer.Revision = a.Signer.Workflow, a.Signer.Revision
		result.Artifacts[name] = artifact
	}
	return result
}

func (r Release) continuous() continuousJSON {
	result := continuousJSON{Schema: Continuous, Profile: profile, Repository: r.Repository, Source: r.Source, Ref: mainRef,
		Qualification: r.Signer.json(), Artifacts: map[string]continuousArtifact{}}
	for name, a := range r.Artifacts {
		artifact := continuousArtifact{Repository: a.Repository, Digest: a.Digest, MediaType: a.MediaType, Platforms: a.Platforms}
		artifact.Build.Source, artifact.Build.Transport, artifact.Build.Signer = a.Source, transport, a.Signer.json()
		result.Artifacts[name] = artifact
	}
	return result
}

func strict(data []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("content after the record")
	}
	return nil
}

// uniqueKeys refuses a key that occurs twice, also in another case. encoding/json would silently take the last one.
func uniqueKeys(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	open, nested := token.(json.Delim)
	if !nested {
		return nil
	}
	seen := map[string]bool{}
	for decoder.More() {
		if open == '{' {
			token, err := decoder.Token()
			if err != nil {
				return err
			}
			key, _ := token.(string)
			if folded := strings.ToLower(key); seen[folded] {
				return fmt.Errorf("duplicate key %q", key)
			} else {
				seen[folded] = true
			}
		}
		if err := uniqueKeys(decoder); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

var (
	commit         = regexp.MustCompile(`^[a-f0-9]{40}$`)
	digest         = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	number         = regexp.MustCompile(`^[1-9][0-9]*$`)
	platform       = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9]+$`)
	productName    = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	componentName  = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*$`)
	repositoryName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)
	imageName      = regexp.MustCompile(`^ghcr\.io(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*){2,}$`)
)

func (s Signer) validate(workflows ...string) error {
	if !slices.Contains(workflows, s.Workflow) {
		return fmt.Errorf("unexpected signer %q", s.Workflow)
	}
	if !commit.MatchString(s.Revision) || !number.MatchString(s.Run.ID) || !number.MatchString(s.Run.Attempt) {
		return fmt.Errorf("invalid revision or run of %s", s.Workflow)
	}
	return nil
}

// Validate checks everything that holds for each release, whoever reads it.
func (r Release) Validate() error {
	if !repositoryName.MatchString(r.Repository) || !commit.MatchString(r.Source) {
		return errors.New("invalid source repository or commit")
	}
	if len(r.Artifacts) == 0 || len(r.Artifacts) > maxComponents {
		return errors.New("invalid number of artifacts")
	}
	switch r.Schema {
	case Versioned:
		if !version.Stable(r.Version) || r.Previous != "" && !version.Stable(r.Previous) || r.Product != "" && !productName.MatchString(r.Product) {
			return errors.New("invalid product or version")
		}
		if err := r.Signer.validate(Finalizer, Images); err != nil {
			return err
		}
	case Continuous:
		if r.Product != "" || r.Version != "" || r.Previous != "" || r.Breaking {
			return errors.New("a continuous release has no version")
		}
		if err := r.Signer.validate(Qualifier); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown schema %d", r.Schema)
	}
	subjects := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(r.Artifacts)) {
		artifact := r.Artifacts[name]
		if err := r.validateArtifact(name, artifact); err != nil {
			return fmt.Errorf("artifact %q: %w", name, err)
		}
		subject := artifact.Repository + "@" + artifact.Digest
		if subjects[subject] {
			return fmt.Errorf("artifact %q: another one has the same digest", name)
		}
		subjects[subject] = true
	}
	return nil
}

func (r Release) validateArtifact(name string, a Artifact) error {
	kind, known := kinds[a.Signer.Workflow]
	if !known || kind.schema != r.Schema || !componentName.MatchString(name) {
		return fmt.Errorf("unexpected name or signer %q", a.Signer.Workflow)
	}
	if err := a.Signer.validate(a.Signer.Workflow); err != nil {
		return err
	}
	// Nothing is reused from an earlier release: the whole candidate comes from one commit.
	if a.Source != r.Source {
		return errors.New("built from another commit than the release")
	}
	if r.Schema == Versioned {
		if (a.Signer.Workflow == Images) != (r.Signer.Workflow == Images) || a.Signer.Revision != r.Signer.Revision || a.Signer.Run != r.Signer.Run {
			return errors.New("signed by another run or revision than the release")
		}
	} else if a.Signer == r.Signer {
		return errors.New("builder and qualifier are the same")
	}
	if !digest.MatchString(a.Digest) || !imageName.MatchString(a.Repository) || a.Repository == Location(r.Repository) {
		return errors.New("invalid repository or digest")
	}
	if want := kind.repository(r.Repository, name); want != "" && a.Repository != want {
		return fmt.Errorf("unexpected repository %s", a.Repository)
	}
	if !slices.Contains(kind.mediaTypes, a.MediaType) {
		return fmt.Errorf("unexpected media type %q", a.MediaType)
	}
	platforms := slices.Sorted(maps.Keys(a.Platforms))
	if kind.platforms != nil && !slices.Equal(platforms, kind.platforms(name)) || kind.platforms == nil && len(platforms) == 0 {
		return fmt.Errorf("unexpected platforms %v", platforms)
	}
	for _, name := range platforms {
		if !platform.MatchString(name) || !digest.MatchString(a.Platforms[name]) {
			return fmt.Errorf("invalid platform %q", name)
		}
	}
	return nil
}

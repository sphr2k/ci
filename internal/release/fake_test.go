package release

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/sphr2k/ci/internal/record"
)

var errInjected = errors.New("injected failure")

// world is a registry and a GitHub repository in memory. It can fail at any write, before or after it took effect.
type world struct {
	t       *testing.T
	main    []string // history of the protected main branch, newest last
	tags    map[string]string
	stored  map[string][]byte
	signed  map[string]bool
	git     map[string]string
	drafts  []Reservation
	built   map[string]record.Artifact // what the registry describes, by REPOSITORY@DIGEST
	vouched bool

	// failAt is the number of the write that fails, 0 for none. After says that it took effect nevertheless.
	failAt int
	after  bool
	writes []string

	broken     map[string]error // reads that fail, by name
	mutable    bool
	late       bool // a Git tag only shows once the release is published
	latest     bool
	beforeSign func()
	onMain     func() // runs when main is read
}

func newWorld(t *testing.T, main ...string) *world {
	return &world{t: t, main: main, tags: map[string]string{}, stored: map[string][]byte{}, signed: map[string]bool{}, git: map[string]string{}, built: map[string]record.Artifact{}, broken: map[string]error{}}
}

func (w *world) publisher(repository string) Publisher {
	return Publisher{Repository: repository, Registry: w, GitHub: w, Evidence: w}
}

func (w *world) write(what string, effect func()) error {
	w.writes = append(w.writes, what)
	failed := w.failAt == len(w.writes)
	if !failed || w.after {
		effect()
	}
	if failed {
		return fmt.Errorf("%s: %w", what, errInjected)
	}
	return nil
}

// job is the running job that releases a product as this record says.
func (w *world) job(release record.Release) Publisher {
	p := w.publisher(release.Repository)
	p.Commit, p.Signer = release.Source, release.Signer
	return p
}

// build stores the artifacts of a release and returns what the build jobs print.
func (w *world) build(release record.Release) map[string]string {
	result := map[string]string{}
	for name, artifact := range release.Artifacts {
		result[name] = artifact.Repository + "@" + artifact.Digest
		w.built[result[name]] = artifact
	}
	return result
}

func (w *world) Describe(_ context.Context, repository, digest string) (string, map[string]string, error) {
	artifact, found := w.built[repository+"@"+digest]
	if !found {
		return "", nil, errors.New("no such artifact")
	}
	return artifact.MediaType, artifact.Platforms, nil
}

func (w *world) Resolve(_ context.Context, repository, tag string) (string, error) {
	return w.tags[repository+":"+tag], w.broken["resolve"]
}

func (w *world) Tag(_ context.Context, repository, digest, tag string) error {
	key := repository + ":" + tag
	if old := w.tags[key]; old != "" && old != digest && !strings.HasSuffix(tag, "main") {
		w.t.Errorf("%s was moved", key)
	}
	return w.write("tag "+key, func() { w.tags[key] = digest })
}

func (w *world) Await(ctx context.Context, repository, digest, tag string) error {
	found, err := w.Resolve(ctx, repository, tag)
	if err == nil && found != digest {
		err = fmt.Errorf("%s:%s shows %q", repository, tag, found)
	}
	return err
}

func (w *world) PushRecord(_ context.Context, repository, tag string, data []byte) error {
	digest, err := record.Digest(data)
	if err != nil {
		return err
	}
	return w.write("record", func() { w.stored[digest], w.tags[repository+":"+tag] = data, digest })
}

func (w *world) PullRecord(_ context.Context, _, digest string) ([]byte, error) {
	if w.stored[digest] == nil {
		return nil, errors.New("no such record")
	}
	return w.stored[digest], w.broken["pull"]
}

func (w *world) Main(context.Context) (string, error) {
	if w.onMain != nil {
		w.onMain()
	}
	return w.main[len(w.main)-1], w.broken["main"]
}

func (w *world) Ancestor(_ context.Context, older, newer string) (bool, error) {
	i, j := slices.Index(w.main, older), slices.Index(w.main, newer)
	return i >= 0 && j >= 0 && i < j, w.broken["ancestor"]
}

func (w *world) Release(_ context.Context, id int64) (Reservation, error) {
	return w.drafts[id-1], w.broken["release"]
}

func (w *world) Find(_ context.Context, tag string) (*Reservation, error) {
	for _, r := range w.drafts {
		if r.Tag == tag {
			return &r, w.broken["find"]
		}
	}
	return nil, w.broken["find"]
}

func (w *world) CreateDraft(_ context.Context, draft Reservation) (Reservation, error) {
	draft.ID = int64(len(w.drafts) + 1)
	return draft, w.write("draft "+draft.Tag, func() { w.drafts = append(w.drafts, draft) })
}

func (w *world) Publish(_ context.Context, id int64, body string, latest bool) error {
	return w.write("publish", func() {
		r := &w.drafts[id-1]
		if !r.Draft {
			w.t.Error("a release was published twice")
		}
		r.Draft, r.Immutable, r.Body = false, !w.mutable, body
		w.latest = latest
	})
}

func (w *world) TagCommit(_ context.Context, tag string) (string, error) {
	if w.late && slices.ContainsFunc(w.drafts, func(r Reservation) bool { return r.Tag == tag && r.Draft }) {
		return "", w.broken["git"]
	}
	return w.git[tag], w.broken["git"]
}

func (w *world) CreateTag(_ context.Context, tag, commit string) error {
	if w.git[tag] != "" {
		w.t.Errorf("the Git tag %s was created twice", tag)
	}
	return w.write("git tag "+tag, func() { w.git[tag] = commit })
}

func (w *world) SignArtifacts(context.Context, record.Release) error {
	return w.write("vouch", func() { w.vouched = true })
}

func (w *world) VerifyArtifacts(_ context.Context, release record.Release) error {
	if release.Signer.Workflow == record.Images && !w.vouched {
		return errors.New("nobody vouches for the images")
	}
	return w.broken["artifacts"]
}

func (w *world) VerifyRecord(_ context.Context, release record.Release, digest string) error {
	if !w.signed[release.Signer.Run.ID+"/"+release.Signer.Run.Attempt+"@"+digest] {
		return errors.New("not signed")
	}
	return w.broken["signature"]
}

func (w *world) SignRecord(_ context.Context, release record.Release, digest string) error {
	return w.write("sign", func() {
		w.signed[release.Signer.Run.ID+"/"+release.Signer.Run.Attempt+"@"+digest] = true
		if w.beforeSign != nil {
			w.beforeSign()
		}
	})
}

// moving tags may change, all others are final.
func (w *world) snapshot() map[string]string {
	result := maps.Clone(w.tags)
	maps.Copy(result, w.git)
	return result
}

func load(t *testing.T, name, repository string) record.Release {
	t.Helper()
	data, err := os.ReadFile("../record/testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	release, err := record.Decode(data, repository)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// rebuilt is the same release from another run: other digests, evidence and record.
func rebuilt(release record.Release, commit, run string) record.Release {
	result := release
	result.Source, result.Signer.Run.ID = commit, run
	result.Artifacts = map[string]record.Artifact{}
	for name, artifact := range release.Artifacts {
		digest := func(old string) string { return old[:len("sha256:")] + strings.Repeat("0", 64-len(run)) + run }
		artifact.Digest = digest(artifact.Digest)
		artifact.Source, artifact.Signer.Run.ID = commit, run
		result.Artifacts[name] = artifact
	}
	return result
}

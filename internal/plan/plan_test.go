package plan

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/sphr2k/ci/internal/gittest"
	"github.com/sphr2k/ci/internal/source"
)

const platform = "../../contracts/testdata/platform-6eb8b09/product.toml"

func evaluate(t *testing.T, repo *gittest.Repository, event Event, inventory *Inventory) Plan {
	t.Helper()
	result, err := try(t, repo, event, inventory)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func try(t *testing.T, repo *gittest.Repository, event Event, inventory *Inventory) (Plan, error) {
	t.Helper()
	opened, err := source.Open(repo.Directory)
	if err != nil {
		t.Fatal(err)
	}
	event.Repository = "sphr2k/platform"
	return Evaluate(event, inventory, opened)
}

func platformRepository(t *testing.T) (*gittest.Repository, string) {
	t.Helper()
	settings, err := os.ReadFile(platform)
	if err != nil {
		t.Fatal(err)
	}
	repo := gittest.New(t)
	return repo, repo.Commit("feat: start", gittest.Files("product.toml", string(settings), "mise.toml", "", "mise.lock", "",
		"projects/platform/go.mod", "", "projects/platform/old.go", "", "projects/forge/go.mod", ""))
}

// jobs says what a pull request runs per product, such as "platform: check, platformctl".
func jobs(p Plan) (result []string) {
	for _, product := range p.Products {
		if !product.Check && len(product.Build) == 0 {
			continue
		}
		parts := []string{"check"}
		if product.CheckProvider {
			parts = append(parts, "provider check")
		}
		for _, target := range product.Build {
			parts = append(parts, target.Name)
		}
		result = append(result, product.Name+": "+strings.Join(parts, ", "))
	}
	return result
}

// The rule and the measurement behind it are in https://github.com/sphr2k/ci/issues/299.
func TestPullRequestsSelectByModule(t *testing.T) {
	all := []string{"cloudflare-provider: check", "forge: check", "platform: check, platformctl", "quadlet-provider: check"}
	for _, test := range []struct {
		name  string
		files map[string]*string
		want  []string
	}{
		{"documentation of a module", gittest.Files("projects/platform/README.md", "a", "projects/platform/docs/a.png", "a"), nil},
		{"documentation of the repository", gittest.Files("README.md", "a"), nil},
		{"tests", gittest.Files("projects/platform/a_test.go", "a", "projects/platform/a/testdata/x.md.golden", "a"), []string{"platform: check"}},
		{"tests and documentation", gittest.Files("projects/platform/a_test.go", "a", "projects/platform/README.md", "a"), []string{"platform: check"}},
		{"CLI", gittest.Files("projects/platform/cmd/platformctl/main.go", "a"), []string{"platform: check, platformctl"}},
		{"agent", gittest.Files("projects/platform/cmd/platform-agent/main.go", "a"), []string{"platform: check, platformctl"}},
		{"embedded file", gittest.Files("projects/platform/internal/a.tmpl", "a"), []string{"platform: check, platformctl"}},
		{"module manifest", gittest.Files("projects/platform/go.mod", "a"), []string{"platform: check, platformctl"}},
		{"deleted source", map[string]*string{"projects/platform/old.go": nil}, []string{"platform: check, platformctl"}},
		{"another product", gittest.Files("projects/forge/main.go", "a"), []string{"forge: check"}},
		{"similar directory", gittest.Files("projects/forge-other/main.go", "a"), nil},
		{"image sources", gittest.Files("projects/kairos/Dockerfile", "a"), nil},
		// https://github.com/sphr2k/ci/issues/291
		{"shared tools", gittest.Files("mise.toml", "a"), all},
		{"shared lock file", gittest.Files("mise.lock", "a"), all},
		{"caller", gittest.Files(".github/workflows/ci.yml", "a"), all},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			repo, base := platformRepository(t)
			head := repo.Commit("change", test.files)
			merge := repo.Commit("merge", nil, base, head)
			result := evaluate(t, repo, Event{Name: "pull_request", SHA: merge, Ref: "refs/pull/1/merge"}, nil)
			if got := jobs(result); !slices.Equal(got, test.want) || result.Base != base || result.Check {
				t.Errorf("got %q, base %s, repository check %t, want %q", got, result.Base, result.Check, test.want)
			}
			for _, product := range result.Products {
				if product.Release.Action != None {
					t.Errorf("a pull request releases %s", product.Name)
				}
			}
		})
	}
}

// https://github.com/sphr2k/ci/issues/370
func TestAProviderIsBuiltOnlyWhenItsInputsChange(t *testing.T) {
	const directory = "projects/cloudflare-provider/"
	const settings = "[[go]]\nproduct = \"cloudflare-provider\"\ndirectory = \"projects/cloudflare-provider\"\n" +
		"provider = \"cloudflare\"\nnot-shipped = [\"main.go\", \"go.mod\", \"go.sum\"]\n"
	const build = "cloudflare-provider: check, terraform-provider-cloudflare"
	const check = "cloudflare-provider: check"
	const provider = "cloudflare-provider: check, provider check"
	for _, test := range []struct {
		name     string
		files    []string
		want     []string
		releases bool
	}{
		{"upstream", []string{directory + "upstream.lock"}, []string{build}, true},
		{"overlay", []string{directory + "transform.go"}, []string{build}, true},
		{"extension", []string{directory + "extensions/readback.go.tmpl"}, []string{build}, true},
		{"upstream and shared tools", []string{"mise.toml", directory + "upstream.lock"}, []string{build}, true},
		{"upstream and builder", []string{directory + "go.mod", directory + "upstream.lock"}, []string{build}, true},
		{"builder", []string{directory + "main.go"}, []string{provider}, false},
		{"builder and its tests", []string{directory + "main.go", directory + "main_test.go"}, []string{provider}, false},
		{"module and shared tools", []string{"mise.toml", "mise.lock", directory + "go.mod", directory + "go.sum"}, []string{provider}, false},
		{"shared tools", []string{"mise.toml", "mise.lock"}, []string{check}, false},
		{"tests", []string{directory + "main_test.go"}, []string{check}, false},
		{"documentation", []string{directory + "README.md"}, nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			repo := gittest.New(t)
			base := repo.Commit("feat: start", gittest.Files("product.toml", settings))
			var files []string
			for _, file := range test.files {
				files = append(files, file, "a")
			}
			head := repo.Commit("fix: change", gittest.Files(files...))
			if got := jobs(evaluate(t, repo, Event{Name: "pull_request", SHA: head}, nil)); !slices.Equal(got, test.want) {
				t.Errorf("a pull request runs %q, want %q", got, test.want)
			}
			const tag = "cloudflare-provider/v0.1.0"
			inventory := &Inventory{Main: Branch{head, true}, Tags: map[string]string{tag: base},
				Releases: []Release{{ID: 1, Tag: tag, Immutable: true, Source: base}}}
			want := "none"
			if test.releases {
				want = "build cloudflare-provider/v0.1.1"
			}
			requireDecisions(t, evaluate(t, repo, Event{Name: "push", SHA: head, Ref: mainRef, Protected: true}, inventory),
				map[string]string{"cloudflare-provider": want})
		})
	}
}

func TestAnUnknownBaseSelectsEverything(t *testing.T) {
	repo, base := platformRepository(t)
	result := evaluate(t, repo, Event{Name: "pull_request", SHA: base}, nil)
	if got := jobs(result); len(got) != 4 || !strings.Contains(result.Products[0].Reason, "comparison with the base failed") {
		t.Errorf("got %q, %s", got, result.Products[0].Reason)
	}
}

func TestEventFromActions(t *testing.T) {
	environment := map[string]string{"GITHUB_EVENT_NAME": "pull_request", "GITHUB_REPOSITORY": "sphr2k/app",
		"GITHUB_REF": "refs/pull/1/merge", "GITHUB_SHA": strings.Repeat("a", 40), "GITHUB_REF_PROTECTED": "false"}
	getenv := func(name string) string { return environment[name] }
	for payload, private := range map[string]bool{
		`{"action":"opened","repository":{"private":false}}`:     false,
		`{"action":"synchronize","repository":{"private":true}}`: true,
	} {
		event, err := EventFromActions(getenv, []byte(payload))
		if err != nil || event.Private != private || event.Name != "pull_request" {
			t.Errorf("%s: %+v, %v", payload, event, err)
		}
	}
	if _, err := EventFromActions(getenv, []byte(`{"action":"opened"}`)); err == nil {
		t.Error("accepted a payload that does not say whether the repository is private")
	}
}

// history builds a repository with one released version per product, as in a run on main.
type history struct {
	*gittest.Repository
	head     string
	releases []Release
	tags     map[string]string
}

func newHistory(t *testing.T) *history {
	repo, head := platformRepository(t)
	return &history{Repository: repo, head: head, tags: map[string]string{}}
}

func (h *history) commit(message string, files ...string) string {
	h.head = h.Commit(message, gittest.Files(files...))
	return h.head
}

func (h *history) release(tag, commit string) {
	h.tags[tag] = commit
	h.releases = append(h.releases, Release{ID: int64(len(h.releases) + 1), Tag: tag, Immutable: true, Source: commit})
}

func (h *history) draft(tag, commit string) {
	h.releases = append(h.releases, Release{ID: int64(len(h.releases) + 1), Tag: tag, Draft: true, Source: commit})
}

func (h *history) push(sha string) (Event, *Inventory) {
	return Event{Name: "push", SHA: sha, Ref: mainRef, Protected: true}, &Inventory{Main: Branch{h.head, true}, Releases: h.releases, Tags: h.tags}
}

func decisions(p Plan) map[string]string {
	result := map[string]string{}
	for _, product := range p.Products {
		decision := product.Release
		result[product.Name] = strings.TrimSpace(fmt.Sprintf("%s %s", decision.Action, decision.Tag))
		if product.Error != "" {
			result[product.Name] = "error"
		}
	}
	return result
}

func requireDecisions(t *testing.T, result Plan, want map[string]string) {
	t.Helper()
	got := decisions(result)
	for name, decision := range want {
		if got[name] != decision {
			t.Errorf("%s: %s, want %s", name, got[name], decision)
		}
	}
}

func TestProductsHaveTheirOwnVersions(t *testing.T) {
	h := newHistory(t)
	for _, tag := range []string{"platform/v0.13.0", "forge/v0.8.1", "quadlet-provider/v0.1.1"} {
		h.release(tag, h.head)
	}
	event, inventory := h.push(h.head)
	requireDecisions(t, evaluate(t, h.Repository, event, inventory), map[string]string{
		"platform": "none", "forge": "none", "quadlet-provider": "none", "cloudflare-provider": "build cloudflare-provider/v0.1.0"})

	h.release("cloudflare-provider/v0.1.0", h.head)
	h.commit("docs: explain", "projects/platform/README.md", "a")
	h.commit("feat(platform)!: replace a flag", "projects/platform/a.go", "a")
	h.commit("fix(forge): repair\n\nBREAKING CHANGE: quoted", "projects/forge/a.go", "a")
	h.commit("chore(deps): update tools", "mise.toml", "b")
	event, inventory = h.push(h.head)
	result := evaluate(t, h.Repository, event, inventory)
	requireDecisions(t, result, map[string]string{"platform": "build platform/v0.14.0", "forge": "build forge/v0.8.2",
		"quadlet-provider": "none", "cloudflare-provider": "none"})
	for _, product := range result.Products {
		if product.Name != "platform" {
			continue
		}
		if len(product.Build) != 3 || !product.Check || !product.Release.Breaking || product.Release.Previous != "v0.13.0" ||
			product.Release.Notes != "- feat(platform)!: replace a flag\n  - **Breaking change** replace a flag" {
			t.Errorf("got %+v", product)
		}
	}
}

func TestADraftIsRecoveredBeforeANewVersion(t *testing.T) {
	h := newHistory(t)
	first := h.head
	h.release("forge/v0.1.0", first)
	reserved := h.commit("fix: a", "projects/forge/a.go", "a")
	h.draft("forge/v0.1.1", reserved)
	event, inventory := h.push(reserved)
	requireDecisions(t, evaluate(t, h.Repository, event, inventory), map[string]string{"forge": "recover forge/v0.1.1"})

	h.commit("feat: b", "projects/forge/b.go", "b")
	event, inventory = h.push(h.head)
	result := evaluate(t, h.Repository, event, inventory)
	requireDecisions(t, result, map[string]string{"forge": "recover forge/v0.1.1"})
	if build := result.Products[1].Build; len(build) != 0 {
		t.Errorf("a recovery builds %v again", build)
	}
	// A rerun of an old commit completes only its own reservation.
	event, inventory = h.push(reserved)
	requireDecisions(t, evaluate(t, h.Repository, event, inventory), map[string]string{"forge": "recover forge/v0.1.1", "platform": "none"})
	event, inventory = h.push(first)
	requireDecisions(t, evaluate(t, h.Repository, event, inventory), map[string]string{"forge": "none", "platform": "none"})
}

func TestAConflictStopsOnlyItsProduct(t *testing.T) {
	for name, change := range map[string]func(h *history, other string){
		"tag without a release":         func(h *history, _ string) { h.tags["forge/v0.2.0"] = h.head },
		"mutable release":               func(h *history, _ string) { h.releases[0].Immutable = false },
		"prerelease":                    func(h *history, _ string) { h.releases[0].Prerelease = true },
		"release without a tag":         func(h *history, _ string) { h.releases[0].Tag = "forge/v0.3.0" },
		"branch name as source":         func(h *history, _ string) { h.releases[0].Source = "main" },
		"source outside main":           func(h *history, other string) { h.releases[0].Source = other },
		"unknown source":                func(h *history, _ string) { h.releases[0].Source = strings.Repeat("b", 40) },
		"duplicate release":             func(h *history, _ string) { h.releases = append(h.releases, h.releases[0]) },
		"two reservations":              func(h *history, _ string) { h.draft("forge/v0.2.0", h.head); h.draft("forge/v0.3.0", h.head) },
		"reservation below a release":   func(h *history, _ string) { h.draft("forge/v0.0.9", h.head) },
		"release and tag are different": func(h *history, _ string) { h.releases[0].Source = h.commit("fix: x", "x", "x") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHistory(t)
			other := h.Commit("fix: elsewhere", gittest.Files("a", "a"))
			h.commit("fix: start again", "b", "b")
			h.head = h.Commit("merge", nil, h.head)
			h.release("forge/v0.1.0", h.head)
			side := h.Commit("side", nil, other)
			h.head = h.Commit("next", nil, h.releases[0].Source)
			change(h, side)
			event, inventory := h.push(h.head)
			result := evaluate(t, h.Repository, event, inventory)
			requireDecisions(t, result, map[string]string{"forge": "error", "platform": "build platform/v0.1.0"})
			if result.Failed() == nil {
				t.Error("the run does not fail")
			}
		})
	}
}

func TestRunsThatCannotRelease(t *testing.T) {
	h := newHistory(t)
	event, inventory := h.push(h.head)
	unprotected := event
	unprotected.Protected = false
	if _, err := try(t, h.Repository, unprotected, inventory); err == nil {
		t.Error("an unprotected branch releases")
	}
	if _, err := try(t, h.Repository, event, nil); err == nil {
		t.Error("released without an inventory")
	}
	if _, err := try(t, h.Repository, event, &Inventory{Main: Branch{h.head, false}}); err == nil {
		t.Error("released from an unprotected main")
	}
	private := event
	private.Private = true
	requireDecisions(t, evaluate(t, h.Repository, private, inventory), map[string]string{"forge": "none", "platform": "none"})
	branch := event
	branch.Ref = "refs/heads/release"
	requireDecisions(t, evaluate(t, h.Repository, branch, nil), map[string]string{"forge": "none", "platform": "none"})
}

func TestScheduledDataIsBuiltAgainAtTheSameCommit(t *testing.T) {
	repo := gittest.New(t)
	head := repo.Commit("feat: start", gittest.Files("workers/a/cloudflare.config.ts", "", "product.toml",
		"[[data]]\nname = \"index\"\ndirectory = \"pipelines/index\"\n"))
	inventory := &Inventory{Main: Branch{head, true}}
	for name, want := range map[string]map[string]string{
		"schedule":          {"index": "build", "": "none"},
		"workflow_dispatch": {"index": "build", "": "build v0.1.0"},
		"push":              {"index": "none", "": "build v0.1.0"},
	} {
		result := evaluate(t, repo, Event{Name: name, SHA: head, Ref: mainRef, Protected: true}, inventory)
		requireDecisions(t, result, want)
		if channel := result.Products[1].Release.Channel; (channel == "index-main") != (name != "push") {
			t.Errorf("%s: channel %q", name, channel)
		}
	}
}

func TestAPushReleasesDataThatHasChanged(t *testing.T) {
	repo := gittest.New(t)
	released := repo.Commit("feat: start", gittest.Files("build.py", "a", "product.toml",
		"[[data]]\nname = \"index\"\ndirectory = \".\"\non-push = true\nnot-shipped = [\"tests\"]\n"))
	inventory := &Inventory{Channels: map[string]string{}}
	push := func(name, sha, action, reason string) {
		t.Helper()
		result := evaluate(t, repo, Event{Name: name, SHA: sha, Ref: mainRef, Protected: true, Private: true}, inventory)
		requireDecisions(t, result, map[string]string{"index": action})
		if got := result.Products[0]; !strings.Contains(got.Reason, reason) || got.Check != (action == "build") || result.Check {
			t.Errorf("got %+v, repository check %t", got, result.Check)
		}
	}
	inventory.Main = Branch{released, true}
	push("push", released, "build", "first release")

	inventory.Channels["index-main"] = released
	push("push", released, "none", "nothing shipped changed since "+released[:12])
	push("schedule", released, "build", "scheduled or requested")
	push("workflow_dispatch", released, "build", "scheduled or requested")

	failed := repo.Commit("fix: build", gittest.Files("build.py", "b"))
	inventory.Main.SHA = failed
	push("push", failed, "build", "shipped files changed since "+released[:12])

	// The next push makes up for a release that has failed or was overtaken.
	next := repo.Commit("docs: explain", gittest.Files("README.md", "a", "tests/a.py", "a"))
	inventory.Main.SHA = next
	push("push", failed, "none", "main has moved on")
	push("push", next, "build", "shipped files changed since "+released[:12])
	inventory.Channels["index-main"] = failed
	push("push", next, "none", "nothing shipped changed since "+failed[:12])
}

func TestDataOfAPrivateRepository(t *testing.T) {
	repo := gittest.New(t)
	head := repo.Commit("feat: start", gittest.Files("product.toml", "[[data]]\nname = \"index\"\ndirectory = \"pipelines/index\"\n"))
	event := Event{Name: "workflow_dispatch", SHA: head, Ref: mainRef, Protected: true, Private: true}
	requireDecisions(t, evaluate(t, repo, event, &Inventory{Main: Branch{head, true}}), map[string]string{"index": "build"})
}

func TestImagesOfAPrivateRepository(t *testing.T) {
	repo := gittest.New(t)
	head := repo.Commit("feat: start", gittest.Files("docker-bake.hcl", "", "product.toml", "initial-version = \"v2.0.0\"\n"))
	event := Event{Name: "push", SHA: head, Ref: mainRef, Protected: true, Private: true}
	requireDecisions(t, evaluate(t, repo, event, &Inventory{Main: Branch{head, true}}), map[string]string{"": "build v2.0.0"})

	// Such a repository has mutable releases.
	inventory := &Inventory{Releases: []Release{{ID: 1, Tag: "v2.0.0", Source: head}}, Tags: map[string]string{"v2.0.0": head}}
	event.SHA = repo.Commit("fix: a", gittest.Files("a", "a"))
	inventory.Main = Branch{event.SHA, true}
	requireDecisions(t, evaluate(t, repo, event, inventory), map[string]string{"": "build v2.0.1"})
}

func TestTheInitialVersionLiftsAnExistingProduct(t *testing.T) {
	repo := gittest.New(t)
	settings := "[[go]]\nimages = [\"./cmd/app\"]\n"
	first := repo.Commit("feat: start", gittest.Files("product.toml", settings, "go.mod", "module app"))
	inventory := &Inventory{Releases: []Release{{ID: 1, Tag: "v0.6.6", Source: first, Immutable: true}}, Tags: map[string]string{"v0.6.6": first}}
	next := func(want string, title string, files ...string) string {
		head := repo.Commit(title, gittest.Files(files...))
		inventory.Main = Branch{head, true}
		requireDecisions(t, evaluate(t, repo, Event{Name: "push", SHA: head, Ref: mainRef, Protected: true}, inventory), map[string]string{"": want})
		return head
	}
	// The setting alone releases nothing.
	next("none", "chore: next major version", "product.toml", settings+"initial-version = \"v2.0.0\"\n")
	second := next("build v2.0.0", "feat!: a", "a.go", "a")
	inventory.Releases = append(inventory.Releases, Release{ID: 2, Tag: "v2.0.0", Source: second, Immutable: true})
	inventory.Tags["v2.0.0"] = second
	next("build v2.0.1", "fix: b", "b.go", "b")
}

func TestARepositoryWithoutAProductOnlyHasChecks(t *testing.T) {
	repo := gittest.New(t)
	base := repo.Commit("a", gittest.Files("a", "a"))
	head := repo.Commit("b", gittest.Files("a", "b"), base)
	if result := evaluate(t, repo, Event{Name: "pull_request", SHA: head}, nil); !result.Check || len(result.Products) != 0 {
		t.Errorf("got %+v", result)
	}
}

package plan

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sphr2k/ci/internal/product"
	"github.com/sphr2k/ci/internal/source"
	"github.com/sphr2k/ci/internal/version"
)

// release plans a run on a branch.
func release(result *Plan, event Event, inventory *Inventory, products []product.Product, repo *source.Repository) error {
	if !event.Protected {
		return errors.New("releases are only published from a protected main branch: protect main, then re-run all jobs")
	}
	if event.Ref == mainRef {
		if inventory == nil {
			return errors.New("a run on main needs a release inventory")
		}
		if !inventory.Main.Protected || !revision.MatchString(inventory.Main.SHA) {
			return errors.New("the inventory does not show a protected main branch")
		}
	}
	for _, p := range products {
		planned := Product{Name: p.Name, Kind: p.Kind, Directory: p.Directory, Build: []product.Target{}}
		decision, err := decide(event, inventory, p, repo)
		if err != nil {
			planned.Error, decision = err.Error(), Decision{Action: None, Reason: "the product cannot be planned"}
		}
		planned.Release, planned.Reason = decision, decision.Reason
		if decision.Action == Build {
			planned.Check, planned.Build = true, p.Targets
		}
		result.Products = append(result.Products, planned)
	}
	return nil
}

func decide(event Event, inventory *Inventory, p product.Product, repo *source.Repository) (Decision, error) {
	none := func(reason string) (Decision, error) { return Decision{Action: None, Reason: reason}, nil }
	switch {
	case event.Ref != mainRef:
		return none("only main releases")
	case p.Kind == product.Data && event.Name == "push" && !p.OnPush:
		return none("the schedule releases data")
	case p.Kind != product.Data && event.Name == "schedule":
		return none("the schedule releases data only")
	case p.Kind != product.Images && p.Kind != product.Data && event.Private:
		return none("only images and data can be released from a private repository")
	case p.Kind == product.Data:
		if inventory.Main.SHA != event.SHA {
			return none("main has moved on")
		}
		return data(event, inventory, p, repo)
	}
	history, err := releases(inventory, p)
	if err != nil {
		return Decision{}, err
	}
	if p.Kind == product.App {
		// The draft of an interrupted release reserves nothing. It has no Git tag, and the next release replaces it.
		history = slices.DeleteFunc(history, func(release Release) bool { return release.Draft })
	}
	drafts := slices.DeleteFunc(slices.Clone(history), func(release Release) bool { return !release.Draft })
	reserved := func(draft Release) (Decision, error) {
		return Decision{Action: Recover, Version: draft.Tag, Tag: p.Tag(draft.Tag), ReleaseID: draft.ID,
			Reason: fmt.Sprintf("version reserved for %.12s is not published yet", draft.Source)}, nil
	}
	if inventory.Main.SHA != event.SHA {
		// A rerun may complete its own reservation. It must not allocate a version while main has moved on.
		if len(drafts) == 1 && drafts[0].Source == event.SHA {
			return reserved(drafts[0])
		}
		return none("main has moved on")
	}
	if err := verify(history, p, event.SHA, inventory.Tags, repo); err != nil {
		return Decision{}, err
	}
	if len(drafts) > 1 || len(drafts) == 1 && !history[0].Draft {
		return Decision{}, errors.New("resolve conflicting release reservations before building another release")
	}
	if len(drafts) == 1 {
		return reserved(drafts[0])
	}
	if len(history) == 0 {
		first := p.InitialVersion
		if first == "" {
			first = version.First
		}
		notes, err := version.Notes(nil)
		return Decision{Action: Build, Version: first, Tag: p.Tag(first), Notes: notes, Reason: "first release"}, err
	}
	return Next(p, history[0], event.SHA, repo)
}

// Next plans the version after a release, from what has shipped since. Its tag has no prefix.
func Next(p product.Product, previous Release, head string, repo *source.Repository) (Decision, error) {
	commits, err := repo.Since(previous.Source, head)
	if err != nil {
		return Decision{}, err
	}
	var shipped []version.Title
	for _, commit := range commits {
		if slices.ContainsFunc(commit.Changed, p.Ships) {
			shipped = append(shipped, version.ParseTitle(commit.Message))
		}
	}
	if len(shipped) == 0 {
		return Decision{Action: None, Reason: "nothing shipped changed since " + previous.Tag}, nil
	}
	next, breaking, err := version.Next(previous.Tag, shipped)
	if err != nil {
		return Decision{}, err
	}
	if version.Compare(next, p.InitialVersion) < 0 {
		next = p.InitialVersion
	}
	notes, err := version.Notes(shipped)
	return Decision{Action: Build, Version: next, Tag: p.Tag(next), Previous: previous.Tag, Breaking: breaking, Notes: notes,
		Reason: fmt.Sprintf("%d shipped changes since %s", len(shipped), previous.Tag)}, err
}

// data has no version. A push compares with the commit that its channel holds, not with the push before: a release that has
// failed or was overtaken by the next push is made up for by that one.
func data(event Event, inventory *Inventory, p product.Product, repo *source.Repository) (Decision, error) {
	build := Decision{Action: Build, Channel: p.Channel(), Reason: "scheduled or requested build"}
	if event.Name != "push" {
		return build, nil
	}
	released, exists := inventory.Channels[p.Channel()]
	if !exists {
		build.Reason = "first release"
		return build, nil
	}
	changed, err := repo.Changed(released, event.SHA)
	if err != nil {
		return Decision{}, err
	}
	if !slices.ContainsFunc(changed, p.Ships) {
		return Decision{Action: None, Reason: fmt.Sprintf("nothing shipped changed since %.12s", released)}, nil
	}
	build.Reason = fmt.Sprintf("shipped files changed since %.12s", released)
	return build, nil
}

// releases returns the versions of a product, newest first, without the prefix of its tags.
func releases(inventory *Inventory, p product.Product) ([]Release, error) {
	var history []Release
	for _, release := range inventory.Releases {
		tag, found := strings.CutPrefix(release.Tag, p.Prefix())
		if !found || !version.Stable(tag) {
			continue
		}
		release.Tag = tag
		history = append(history, release)
	}
	slices.SortFunc(history, func(a, b Release) int { return version.Compare(b.Tag, a.Tag) })
	for i := range history[:max(len(history)-1, 0)] {
		if history[i].Tag == history[i+1].Tag {
			return nil, fmt.Errorf("several releases of %s", p.Tag(history[i].Tag))
		}
	}
	return history, nil
}

// verify checks that releases and tags agree and lie on the history of main.
func verify(history []Release, p product.Product, head string, tags map[string]string, repo *source.Repository) error {
	released := map[string]bool{}
	for _, release := range history {
		tag := p.Tag(release.Tag)
		released[tag] = true
		ancestor := false
		if revision.MatchString(release.Source) {
			var err error
			if ancestor, err = repo.Ancestor(release.Source, head); err != nil {
				return err
			}
		}
		tagged, exists := tags[tag]
		switch {
		case release.Prerelease || !ancestor:
			return fmt.Errorf("release %s was not made from the history of main", tag)
		case exists && tagged != release.Source:
			return fmt.Errorf("tag %s and its release name different commits", tag)
		case !exists && !release.Draft:
			return fmt.Errorf("published release %s has no Git tag", tag)
		// The releases of private image repositories are mutable. Their signed record holds the digests.
		case !release.Draft && !release.Immutable && p.Kind != product.Images:
			return fmt.Errorf("published release %s is mutable", tag)
		}
	}
	for tag := range tags {
		if plain, found := strings.CutPrefix(tag, p.Prefix()); found && version.Stable(plain) && !released[tag] {
			return fmt.Errorf("tag %s has no release", tag)
		}
	}
	return nil
}

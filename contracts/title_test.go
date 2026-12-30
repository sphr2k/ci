package contracts

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/sphr2k/ci/internal/workflow"
)

// GitHub looks for a required check only in the newest run of a workflow file. An edit of a pull request may therefore
// start only the file whose sole check is the title. See https://github.com/sphr2k/ci/issues/303.
func TestAnEditStartsOnlyTheTitleCheck(t *testing.T) {
	callers, err := filepath.Glob(filepath.Join(root(t), "scaffold/*/.github/workflows/*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	own, err := filepath.Glob(filepath.Join(root(t), ".github/workflows/*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	edited := 0
	for _, file := range slices.Concat(callers, own) {
		caller, err := workflow.Load(file)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(caller.On.PullRequest.Types, "edited") {
			continue
		}
		edited++
		uses := "sphr2k/ci/.github/workflows/title.yml@main"
		if slices.Contains(own, file) {
			uses = "./.github/workflows/title.yml"
		}
		if len(caller.Jobs) != 1 || caller.Jobs["ci"].Uses != uses {
			t.Errorf("an edit also starts %v in %s", caller.Jobs, file)
		}
	}
	if edited != 4 {
		t.Errorf("%d of 3 templates and this repository check an edited title", edited)
	}
	if jobs := load(t, "title.yml").Jobs; len(jobs) != 1 || len(jobs["title"].Steps) == 0 {
		t.Errorf("title.yml has other checks than ci / title: %v", jobs)
	}
	if _, exists := load(t, "product.yml").Jobs["title"]; exists {
		t.Error("product.yml checks the title as well")
	}
}

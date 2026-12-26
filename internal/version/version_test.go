package version

import (
	"strings"
	"testing"
)

func titles(messages ...string) (result []Title) {
	for _, message := range messages {
		result = append(result, ParseTitle(message))
	}
	return result
}

func TestNext(t *testing.T) {
	quoted := "fix(deps): update module to v94\n\nBREAKING CHANGE: `Edit` is renamed\n" + strings.Repeat("* note\n", 9000)
	for _, test := range []struct {
		previous string
		messages []string
		want     string
		breaking bool
	}{
		{"v0.1.0", []string{"fix: repair call"}, "v0.1.1", false},
		{"v0.1.0", []string{"perf(cli): cache state"}, "v0.1.1", false},
		{"v0.1.0", []string{"refactor: migrate renderer", "chore(deps): update package"}, "v0.1.1", false},
		{"v0.1.0", []string{"Merge older PR"}, "v0.1.1", false},
		{"v0.1.1", []string{"fix: repair call", "feat: add command"}, "v0.2.0", false},
		{"v0.1.1", []string{"FEAT: add command"}, "v0.2.0", false},
		{"v0.2.3", []string{"fix(api)!: remove field"}, "v0.3.0", true},
		{"v1.2.3", []string{"fix(api)!: remove field"}, "v2.0.0", true},
		{"v1.2.3", []string{"feat!: replace API\n\nMigrate before updating"}, "v2.0.0", true},
		{"v1.2.3", []string{quoted}, "v1.2.4", false},
		{"v1.9.9", []string{"feat: count"}, "v1.10.0", false},
	} {
		got, breaking, err := Next(test.previous, titles(test.messages...))
		if err != nil || got != test.want || breaking != test.breaking {
			t.Errorf("Next(%s, %.60q) = %s, %t, %v, want %s, %t", test.previous, test.messages, got, breaking, err, test.want, test.breaking)
		}
	}
	if _, _, err := Next("1.2.3", nil); err == nil {
		t.Error("accepted a version without v")
	}
}

func TestValidate(t *testing.T) {
	for _, title := range []string{"feat(runtime)!: migrate identity", "chore(deps): update build input", "Fix: x"} {
		if err := Validate(title); err != nil {
			t.Errorf("%q: %v", title, err)
		}
	}
	for _, title := range []string{"", "new feature", "feat: ", "feat:  ", "feat:x", "unrecognized: attempt", "BREAKING CHANGE: x"} {
		if Validate(title) == nil {
			t.Errorf("accepted %q", title)
		}
	}
}

func TestNotes(t *testing.T) {
	got, err := Notes(titles("feat(api)!: drop v1\n\nbody", "fix: b"))
	if want := "- feat(api)!: drop v1\n  - **Breaking change** drop v1\n- fix: b"; err != nil || got != want {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := Notes(titles("fix: " + strings.Repeat("a", maxNotes))); err == nil {
		t.Error("accepted oversized notes")
	}
}

func TestCompare(t *testing.T) {
	if Compare("v0.10.0", "v0.9.1") <= 0 || Compare("v1.0.0", "v1.0.0") != 0 || Compare("v1.0.1", "v1.1.0") >= 0 {
		t.Error("versions are not ordered by number")
	}
}

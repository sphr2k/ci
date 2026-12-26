// Package version derives product versions from Conventional Commit titles.
package version

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// First is the version of a product's first release.
const First = "v0.1.0"

// maxNotes keeps the notes below the size of a release body.
const maxNotes = 28_000

var (
	stable = regexp.MustCompile(`^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$`)
	header = regexp.MustCompile(`^(\w*)(?:\((.*)\))?(!?): (.*)$`)
	types  = []string{"build", "chore", "ci", "docs", "feat", "fix", "perf", "refactor", "revert", "security", "style", "test"}
)

// Title is the first line of a commit message.
type Title struct {
	Text     string
	Type     string
	Subject  string
	Breaking bool
}

// ParseTitle reads the first line of a message. A title that is no Conventional Commit has no type. The rest of the
// message does not count: an update quotes the changelog of its package, with that package's breaking changes.
func ParseTitle(message string) Title {
	text, _, _ := strings.Cut(message, "\n")
	title := Title{Text: strings.TrimSuffix(text, "\r")}
	if match := header.FindStringSubmatch(title.Text); match != nil {
		title.Type, title.Subject, title.Breaking = strings.ToLower(match[1]), match[4], match[3] == "!"
	}
	return title
}

// Validate rejects a pull request title that does not set a version.
func Validate(title string) error {
	parsed := ParseTitle(title)
	if !slices.Contains(types, parsed.Type) || strings.TrimSpace(parsed.Subject) == "" {
		return errors.New("use a Conventional Commit pull request title, such as fix(cli): validate output")
	}
	return nil
}

// Stable reports whether a value looks like v1.2.3.
func Stable(value string) bool { return stable.MatchString(value) }

func numbers(value string) (result [3]uint64, err error) {
	match := stable.FindStringSubmatch(value)
	if match == nil {
		return result, fmt.Errorf("invalid version %q", value)
	}
	for i := range result {
		if result[i], err = strconv.ParseUint(match[i+1], 10, 64); err != nil {
			return result, fmt.Errorf("invalid version %q: %w", value, err)
		}
	}
	return result, nil
}

// Compare orders two stable versions. An invalid one sorts first.
func Compare(a, b string) int {
	left, _ := numbers(a)
	right, _ := numbers(b)
	return cmp.Or(cmp.Compare(left[0], right[0]), cmp.Compare(left[1], right[1]), cmp.Compare(left[2], right[2]))
}

// Next returns the version after previous. A feature raises the minor version, a breaking change the major version, or
// the minor version before v1.0.0. Everything else raises the patch version, also a title that is no Conventional Commit.
func Next(previous string, titles []Title) (next string, breaking bool, err error) {
	parts, err := numbers(previous)
	if err != nil {
		return "", false, err
	}
	feature := false
	for _, title := range titles {
		breaking = breaking || title.Breaking
		feature = feature || title.Type == "feat"
	}
	switch {
	case breaking && parts[0] > 0:
		parts = [3]uint64{parts[0] + 1, 0, 0}
	case breaking || feature:
		parts = [3]uint64{parts[0], parts[1] + 1, 0}
	default:
		parts[2]++
	}
	return fmt.Sprintf("v%d.%d.%d", parts[0], parts[1], parts[2]), breaking, nil
}

// Notes lists the changes of a release.
func Notes(titles []Title) (string, error) {
	if len(titles) == 0 {
		return "Initial verified product release.", nil
	}
	var lines []string
	for _, title := range titles {
		lines = append(lines, "- "+title.Text)
		if title.Breaking {
			lines = append(lines, "  - **Breaking change** "+title.Subject)
		}
	}
	notes := strings.Join(lines, "\n")
	if utf8.RuneCountInString(notes) > maxNotes {
		return "", errors.New("release notes exceed the supported reservation size")
	}
	return notes, nil
}

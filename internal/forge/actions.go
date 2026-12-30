package forge

import (
	"crypto/rand"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
)

// escape protects the characters that have a meaning in a workflow command.
var escape = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")

// Mask hides a value from the log of the job. GitHub compares line by line, so each line is hidden on its own.
func (c *Client) Mask(value string) {
	for line := range strings.FieldsFuncSeq(value, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if strings.TrimSpace(line) != "" {
			_, _ = fmt.Fprintf(c.Commands, "::add-mask::%s\n", escape.Replace(line))
		}
	}
}

// Export passes variables to the later steps of the job. `file` is GITHUB_ENV.
func Export(file string, values map[string]string) error {
	var text strings.Builder
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if !namePattern.MatchString(name) {
			return fmt.Errorf("invalid variable name %q", name)
		}
		// A random end marker, so a value cannot add variables of its own.
		end := "EOF_" + rand.Text()
		fmt.Fprintf(&text, "%s<<%s\n%s\n%s\n", name, end, values[name], end)
	}
	output, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if _, err := output.WriteString(text.String()); err != nil {
		_ = output.Close()
		return err
	}
	return output.Close()
}

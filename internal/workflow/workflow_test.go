package workflow

import "testing"

func TestEvaluate(t *testing.T) {
	context := map[string]string{"inputs.name": "agent", "inputs.empty": "", "github.run_attempt": "2"}
	for value, want := range map[string]string{
		"plain":                                "plain",
		"a-${{ inputs.name }}":                 "a-agent",
		"${{ inputs.empty || 'root' }}":        "root",
		"${{ inputs.name || 'root' }}":         "agent",
		"${{ inputs.empty }}":                  "",
		"${{ github.run_attempt }}-${{ '' }}.": "2-.",
	} {
		if got, err := Evaluate(value, context); err != nil || got != want {
			t.Errorf("Evaluate(%q) = %q, %v, want %q", value, got, err, want)
		}
	}
	for _, value := range []string{"${{ inputs.unknown }}", "${{ inputs.name && 'x' }}", "${{ format('{0}', inputs.name) }}"} {
		if got, err := Evaluate(value, context); err == nil {
			t.Errorf("Evaluate(%q) = %q, want an error", value, got)
		}
	}
}

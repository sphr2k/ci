package contracts

import (
	"path"
	"testing"

	"github.com/sphr2k/ci/internal/record"
)

// Published records name the workflows that have signed. Consumers trust these names, so the files cannot be renamed.
func TestEverySignerIsAWorkflow(t *testing.T) {
	for _, signer := range []string{record.Finalizer, record.Qualifier, record.Images, record.GoCLI, record.GoImage, record.Provider, record.Packages, record.Docker} {
		if jobs := load(t, path.Base(signer)).Jobs; len(jobs) == 0 {
			t.Errorf("%s has no jobs", signer)
		}
	}
}

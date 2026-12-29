package stack

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

// Preparation completes the OpenTofu root of a stack.
type Preparation struct {
	// Directory is the checkout of the deployment repository.
	Directory, Name string
	// Apply uses the saved plan, which contains the references of the release. Only a plan checks the release and needs
	// Records.
	Apply   bool
	Records Records
	Client  Client
	// Token is the job's GitHub token.
	Token string
}

// Prepare copies the shared files into the root and returns the variables for the later steps of the job.
func (p Preparation) Prepare(ctx context.Context) (map[string]string, error) {
	own := os.DirFS(filepath.Join(p.Directory, "stacks", p.Name))
	config, err := ReadConfig(own)
	if err != nil {
		return nil, err
	}
	files, err := filepath.Glob(filepath.Join(p.Directory, "stacks", "*.tf"))
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(p.Directory, "stacks", p.Name, "tofu", filepath.Base(file)), text, 0o644); err != nil {
			return nil, err
		}
	}
	values := map[string]string{"TF_CLI_ARGS_init": "-backend-config=key=" + p.Name + "/terraform.tfstate"}
	if config.CLIConfig != "" {
		if values["TF_CLI_CONFIG_FILE"], err = filepath.Abs(filepath.Join(p.Directory, config.CLIConfig)); err != nil {
			return nil, err
		}
	}
	if !p.Apply {
		references, err := pinned(ctx, p.Records, os.DirFS(p.Directory), p.Name)
		if err != nil {
			return nil, err
		}
		if references != nil {
			text, err := json.Marshal(references)
			if err != nil {
				return nil, err
			}
			values["TF_VAR_worker_references"] = string(text)
		}
	}
	if config.Setup == nil {
		return values, nil
	}
	resolved, err := config.Setup.Resolve(ctx, p.Client, own, p.Apply, p.Token)
	if err != nil {
		return nil, err
	}
	for _, variable := range slices.Sorted(maps.Keys(resolved)) {
		if _, exists := values[variable]; exists {
			return nil, fmt.Errorf("the setup sets %s, which belongs to CI", variable)
		}
		values[variable] = resolved[variable]
	}
	return values, nil
}

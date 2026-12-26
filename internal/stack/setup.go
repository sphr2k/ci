package stack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/sphr2k/ci/internal/forge"
)

// Config is stack.json. A stack without differences has none.
type Config struct {
	// Components of the release that the stack rolls out. Default is the component with the name of the stack.
	Components []string `json:"components,omitempty"`
	// PortalConfig lists the components instead.
	PortalConfig string `json:"portalConfig,omitempty"`
	// CLIConfig is the path of the OpenTofu CLI configuration.
	CLIConfig string `json:"cliConfig,omitempty"`
	Setup     *Setup `json:"setup,omitempty"`
}

// Setup declares the variables that a stack needs besides its leased credentials. It contains names only. CI resolves,
// masks and exports the values. No code of the stack runs for it.
type Setup struct {
	// Secrets maps a variable to a secret of the stack's Doppler config.
	Secrets map[string]string `json:"secrets,omitempty"`
	// SecretMaps maps a variable to a JSON object with several secrets.
	SecretMaps map[string]SecretMap `json:"secretMaps,omitempty"`
	// ApplyEnv names variables of the job that later steps of an apply may use. Only GH_TOKEN is supported.
	ApplyEnv []string `json:"applyEnv,omitempty"`
	// ApplyLeases are further credentials for an apply, under names of their own.
	ApplyLeases []Lease `json:"applyLeases,omitempty"`
}

// SecretMap selects the secrets of one JSON object.
type SecretMap struct {
	Names      []string    `json:"names,omitempty"`
	References *References `json:"references,omitempty"`
}

// References takes the names from a YAML file of the stack: every value of one of the fields that is written like
// SECRET_NAME. Other values of these fields are not names of secrets.
type References struct {
	File   string   `json:"file"`
	Fields []string `json:"fields"`
}

// Lease is one more R2 directory that the Forge policy grants the stack.
type Lease struct {
	Type     string `json:"type"`
	R2Prefix string `json:"r2Prefix"`
	// Env maps AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and AWS_SESSION_TOKEN to variables of the stack.
	Env map[string]string `json:"env"`
}

// Client is the part of the Forge client that a setup uses.
type Client interface {
	Secrets(ctx context.Context, names []string) (map[string]string, error)
	Lease(ctx context.Context, s forge.Selection) (map[string]string, error)
	Mask(value string)
}

const jobToken = "GH_TOKEN"

var (
	secretName = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	inputName  = regexp.MustCompile(`^TF_VAR_[A-Za-z_][A-Za-z0-9_]*$`)
	r2Fields   = []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"}
	// These steer the runner, its tools or the job's own credentials.
	reserved         = []string{"BASHOPTS", "CDPATH", "ENV", "HOME", "IFS", "PATH", "SHELL", "SHELLOPTS", "TMPDIR", "USER", jobToken}
	reservedPrefixes = []string{"ACTIONS_", "AWS_", "BASH_", "CLOUDFLARE_", "DOPPLER_", "DYLD_", "FORGE_", "GIT_", "GITHUB_", "HTTP",
		"LD_", "MISE_", "NODE_", "NO_PROXY", "OCI_", "PYTHON", "RUNNER_", "SSL_", "TF_", "TOFU_"}
)

func checkDestination(name string) error {
	if inputName.MatchString(name) {
		return nil
	}
	if !secretName.MatchString(name) || slices.Contains(reserved, name) ||
		slices.ContainsFunc(reservedPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
		return fmt.Errorf("%q is no variable that a stack may set", name)
	}
	return nil
}

// ReadConfig reads stack.json from the directory of a stack and refuses what it does not know.
func ReadConfig(directory fs.FS) (Config, error) {
	var config Config
	content, err := fs.ReadFile(directory, "stack.json")
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	} else if err == nil {
		err = decode(content, &config)
	}
	if err != nil {
		return config, fmt.Errorf("stack.json: %w", err)
	}
	// The former hook is never run. Ignoring it would leave out variables without a word.
	if _, err := fs.Stat(directory, "setup.py"); err == nil && config.Setup == nil {
		return config, errors.New("setup.py is not supported, declare `setup` in stack.json")
	}
	if config.Setup != nil {
		if err := config.Setup.validate(); err != nil {
			return config, fmt.Errorf("stack.json: setup: %w", err)
		}
	}
	return config, nil
}

func decode(content []byte, value any) error {
	if err := unique(json.NewDecoder(bytes.NewReader(content))); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected content after the object")
	}
	return nil
}

// unique refuses a key that occurs twice in one object. encoding/json would silently take the last one.
func unique(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, nested := token.(json.Delim)
	if !nested {
		return nil
	}
	seen := map[any]bool{}
	for decoder.More() {
		if delimiter == '{' {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			if seen[key] {
				return fmt.Errorf("duplicate key %q", key)
			}
			seen[key] = true
		}
		if err := unique(decoder); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

func (s Setup) validate() error {
	destinations := map[string]bool{}
	add := func(name string) error {
		if destinations[name] {
			return fmt.Errorf("%s is set twice", name)
		}
		destinations[name] = true
		return checkDestination(name)
	}
	for destination, secret := range s.Secrets {
		if err := add(destination); err != nil {
			return err
		}
		if !secretName.MatchString(secret) {
			return fmt.Errorf("invalid secret name %q", secret)
		}
	}
	for destination, selection := range s.SecretMaps {
		if err := add(destination); err != nil {
			return err
		}
		if err := selection.validate(); err != nil {
			return fmt.Errorf("%s: %w", destination, err)
		}
	}
	for _, name := range s.ApplyEnv {
		if name != jobToken || len(s.ApplyEnv) != 1 {
			return fmt.Errorf("applyEnv supports only %s, once", jobToken)
		}
	}
	for _, lease := range s.ApplyLeases {
		if lease.Type != forge.CloudflareR2 || !fs.ValidPath(strings.TrimSuffix(lease.R2Prefix, "/")) || !strings.HasSuffix(lease.R2Prefix, "/") {
			return fmt.Errorf("applyLeases supports only %s with an r2Prefix such as example/", forge.CloudflareR2)
		}
		if !slices.Equal(slices.Sorted(maps.Keys(lease.Env)), r2Fields) {
			return fmt.Errorf("an R2 lease has to name %s", strings.Join(r2Fields, ", "))
		}
		for _, destination := range lease.Env {
			if err := add(destination); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m SecretMap) validate() error {
	for i, name := range m.Names {
		if !secretName.MatchString(name) || slices.Contains(m.Names[:i], name) {
			return fmt.Errorf("invalid or repeated secret name %q", name)
		}
	}
	if m.References == nil {
		if len(m.Names) == 0 {
			return errors.New("selects no secret")
		}
		return nil
	}
	if !fs.ValidPath(m.References.File) || path.Ext(m.References.File) != ".yaml" || len(m.References.Fields) == 0 {
		return errors.New("references need a YAML file of the stack and at least one field")
	}
	return nil
}

// names returns the secrets of the object, sorted.
func (m SecretMap) names(directory fs.FS) ([]string, error) {
	names := slices.Clone(m.Names)
	if m.References != nil {
		content, err := fs.ReadFile(directory, m.References.File)
		if err != nil {
			return nil, err
		}
		var document yaml.Node
		if err := yaml.Unmarshal(content, &document); err != nil {
			return nil, fmt.Errorf("%s: %w", m.References.File, err)
		}
		found := len(names)
		names = appendReferences(names, &document, m.References.Fields)
		if len(names) == found {
			return nil, fmt.Errorf("%s references no secret", m.References.File)
		}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

func appendReferences(names []string, node *yaml.Node, fields []string) []string {
	for i, child := range node.Content {
		value := child
		if value.Kind == yaml.AliasNode {
			value = value.Alias
		}
		if node.Kind == yaml.MappingNode && i%2 == 1 && value.Kind == yaml.ScalarNode &&
			slices.Contains(fields, node.Content[i-1].Value) && secretName.MatchString(value.Value) {
			names = append(names, value.Value)
		}
		names = appendReferences(names, child, fields)
	}
	return names
}

// Resolve returns the variables for the later steps of the job. An error leaves nothing to export, so OpenTofu does not
// start with a part of them. `token` is the job's GitHub token.
func (s Setup) Resolve(ctx context.Context, client Client, directory fs.FS, apply bool, token string) (map[string]string, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	wanted := slices.Collect(maps.Values(s.Secrets))
	members := map[string][]string{}
	for destination, selection := range s.SecretMaps {
		names, err := selection.names(directory)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", destination, err)
		}
		members[destination] = names
		wanted = append(wanted, names...)
	}
	values := map[string]string{}
	if len(wanted) > 0 {
		slices.Sort(wanted)
		secrets, err := client.Secrets(ctx, slices.Compact(wanted))
		if err != nil {
			return nil, err
		}
		for destination, name := range s.Secrets {
			values[destination] = secrets[name]
		}
		for destination, names := range members {
			object := map[string]string{}
			for _, name := range names {
				object[name] = secrets[name]
			}
			text, err := encode(object)
			if err != nil {
				return nil, err
			}
			// Quotes and line ends are escaped here, so the masks of the single values do not cover this text.
			client.Mask(text)
			values[destination] = text
		}
	}
	if !apply {
		return values, nil
	}
	for _, name := range s.ApplyEnv {
		if token == "" {
			return nil, fmt.Errorf("the job has no %s", name)
		}
		values[name] = token
	}
	for _, lease := range s.ApplyLeases {
		leased, err := client.Lease(ctx, forge.Selection{Types: []string{lease.Type}, R2Prefix: lease.R2Prefix})
		if err != nil {
			return nil, err
		}
		for field, destination := range lease.Env {
			values[destination] = leased[field]
		}
	}
	return values, nil
}

// encode writes characters such as & as they are, like the former hooks.
func encode(object map[string]string) (string, error) {
	var text strings.Builder
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(object)
	return strings.TrimSuffix(text.String(), "\n"), err
}

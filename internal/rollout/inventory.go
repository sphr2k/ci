// Package rollout decides whether a published state is running: every Application that it declares exists, and Argo CD
// reports it synced and healthy at the published revision.
package rollout

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// rootFile is the Application that syncs all others.
const rootFile = "root-app.yaml"

// Application identifies one Application. The project keeps apps with the same name in different scopes apart.
type Application struct {
	Namespace, Name, Project string
}

func (a Application) String() string { return a.Namespace + "/" + a.Name }

type manifest struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name      string `yaml:"name"`
		Namespace string `yaml:"namespace"`
	} `yaml:"metadata"`
	Spec struct {
		Project string `yaml:"project"`
		Source  struct {
			Path string `yaml:"path"`
		} `yaml:"source"`
		Generators []map[string]struct {
			Elements []map[string]any `yaml:"elements"`
		} `yaml:"generators"`
		Template struct {
			Metadata struct {
				Name      string `yaml:"name"`
				Namespace string `yaml:"namespace"`
			} `yaml:"metadata"`
			Spec struct {
				Project string `yaml:"project"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

func (m manifest) application() Application {
	return Application{m.Metadata.Namespace, m.Metadata.Name, m.Spec.Project}
}

var elementName = regexp.MustCompile(`^\{\{\s*\.(\w+)\s*\}\}$`)

// children returns what an ApplicationSet generates. It supports lists only and refuses the rest, because a child that
// it overlooked would not be waited for.
func (m manifest) children() ([]Application, error) {
	field := elementName.FindStringSubmatch(m.Spec.Template.Metadata.Name)
	if field == nil {
		return nil, fmt.Errorf("ApplicationSet %s: unsupported name template %q", m.Metadata.Name, m.Spec.Template.Metadata.Name)
	}
	namespace, project := m.Spec.Template.Metadata.Namespace, m.Spec.Template.Spec.Project
	if namespace == "" {
		namespace = m.Metadata.Namespace
	}
	if project == "" || strings.Contains(namespace+project, "{{") {
		return nil, fmt.Errorf("ApplicationSet %s: unsupported project or namespace", m.Metadata.Name)
	}
	var result []Application
	for _, generator := range m.Spec.Generators {
		list, exists := generator["list"]
		if !exists || len(generator) != 1 {
			return nil, fmt.Errorf("ApplicationSet %s: only list generators are supported", m.Metadata.Name)
		}
		for _, element := range list.Elements {
			name, _ := element[field[1]].(string)
			if name == "" {
				return nil, fmt.Errorf("ApplicationSet %s: an element has no %s", m.Metadata.Name, field[1])
			}
			result = append(result, Application{namespace, name, project})
		}
	}
	return result, nil
}

// Expected reads the Applications of a published state, the root first. `published` is the checkout of its revision.
func Expected(published fs.FS) ([]Application, error) {
	roots, err := manifests(published, rootFile)
	if err != nil {
		return nil, err
	}
	if len(roots) != 1 || roots[0].Kind != "Application" || !fs.ValidPath(roots[0].Spec.Source.Path) {
		return nil, fmt.Errorf("%s: expected one Application with a source path", rootFile)
	}
	result := []Application{roots[0].application()}
	err = fs.WalkDir(published, roots[0].Spec.Source.Path, func(file string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !slices.Contains([]string{".yaml", ".yml", ".json"}, path.Ext(file)) {
			return err
		}
		found, err := manifests(published, file)
		if err != nil {
			return err
		}
		for _, item := range found {
			if !strings.HasPrefix(item.APIVersion, "argoproj.io/") {
				continue
			}
			switch item.Kind {
			case "Application":
				result = append(result, item.application())
			case "ApplicationSet":
				children, err := item.children()
				if err != nil {
					return fmt.Errorf("%s: %w", file, err)
				}
				result = append(result, children...)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, application := range result {
		if application.Name == "" || application.Namespace == "" || application.Project == "" || seen[application.String()] {
			return nil, fmt.Errorf("incomplete or repeated Application %s", application)
		}
		seen[application.String()] = true
	}
	// A root without children is far more likely a rendering mistake than an empty cluster.
	if len(result) == 1 {
		return nil, errors.New("the published state declares no Application besides the root")
	}
	return result, nil
}

func manifests(files fs.FS, file string) ([]manifest, error) {
	content, err := fs.ReadFile(files, file)
	if err != nil {
		return nil, err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(content))
	var result []manifest
	for {
		var kind struct {
			Kind string `yaml:"kind"`
		}
		var document yaml.Node
		if err := decoder.Decode(&document); errors.Is(err, io.EOF) {
			return result, nil
		} else if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		if err := document.Decode(&kind); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		if !strings.HasPrefix(kind.Kind, "Application") {
			continue
		}
		var item manifest
		if err := document.Decode(&item); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		result = append(result, item)
	}
}

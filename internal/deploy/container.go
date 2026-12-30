package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Container is the container of a Worker. Its class comes from the Worker.
type Container struct {
	// Image is REPOSITORY@DIGEST. Cloudflare runs its variant for linux/amd64.
	Image string `json:"image"`
	// Binding is the name under which the Worker finds the container.
	Binding      string `json:"binding"`
	InstanceType string `json:"instanceType"`
	MaxInstances int    `json:"maxInstances"`
}

const cloudflareRegistry = "registry.cloudflare.com"

func (c *Container) binding(class string) map[string]any {
	return map[string]any{"name": c.Binding, "type": "durable_object_namespace", "class_name": class}
}

// copy brings the image to Cloudflare's registry, the only one it starts images from.
func (c *Container) copy(ctx context.Context, api cloudflare, worker string) (string, error) {
	match := reference.FindStringSubmatch(c.Image)
	if match == nil || c.Binding == "" || c.InstanceType == "" || c.MaxInstances < 1 {
		return "", errors.New("it needs an image that is pinned by digest, a binding, an instance type and a number of instances")
	}
	_, platforms, err := api.Registry.Describe(ctx, match[1], match[2])
	if err != nil {
		return "", err
	}
	image := platforms["linux/amd64"]
	if image == "" {
		return "", errors.New("the image is not for linux/amd64")
	}
	var login struct {
		Account  string `json:"account_id"`
		Host     string `json:"registry_host"`
		Username string
		Password string
	}
	if err := api.call(ctx, http.MethodPost, "/containers/registries/"+cloudflareRegistry+"/credentials",
		map[string]any{"expiration_minutes": 15, "permissions": []string{"push", "pull"}}, &login); err != nil {
		return "", err
	}
	if login.Host != cloudflareRegistry || login.Account != api.account || login.Username == "" || login.Password == "" {
		return "", errors.New("the login from Cloudflare is for another registry")
	}
	target := cloudflareRegistry + "/" + api.account + "/" + worker
	to := api.login(cloudflareRegistry, login.Username, login.Password)
	return target + "@" + image, api.Registry.CopyImage(ctx, match[1], image, to, target, strings.Replace(image, ":", "-", 1))
}

// application is the running container at Cloudflare.
type application struct {
	ID               string
	Name             string
	SchedulingPolicy string `json:"scheduling_policy"`
	ActiveRollout    string `json:"active_rollout_id"`
	Configuration    struct{ Image string }
}

const applications = "/containers/applications"

func find(ctx context.Context, api cloudflare, worker string) (*application, error) {
	var found []application
	if err := api.call(ctx, http.MethodGet, applications+"?name="+url.QueryEscape(worker), nil, &found); err != nil || len(found) == 0 {
		return nil, err
	}
	if len(found) > 1 || found[0].Name != worker || found[0].SchedulingPolicy != "default" || !workerName.MatchString(found[0].ID) {
		return nil, errors.New("unexpected container applications")
	}
	return &found[0], nil
}

// active returns the image that runs now. It is empty before the first installation.
func (c *Container) active(ctx context.Context, api cloudflare, worker string) (string, error) {
	found, err := find(ctx, api, worker)
	if err != nil || found == nil {
		return "", err
	}
	return found.Configuration.Image, nil
}

// link lets the container run the image and activates the Worker: afterwards if the container exists, so the Worker never
// meets an older one, and before if it does not, because Cloudflare connects a container only to an active class.
func (c *Container) link(ctx context.Context, api cloudflare, worker, class, image string, bindings []map[string]any, activate func(context.Context) error) error {
	app, err := find(ctx, api, worker)
	if err != nil {
		return err
	}
	existed := app != nil
	configuration := map[string]any{"image": image, "instance_type": c.InstanceType}
	if !existed {
		namespace, err := c.namespace(ctx, api, worker, class, bindings)
		if err != nil {
			return err
		}
		if err := activate(ctx); err != nil {
			return err
		}
		app = &application{}
		if err := api.call(ctx, http.MethodPost, applications, map[string]any{"name": worker, "scheduling_policy": "default", "instances": 0, "max_instances": c.MaxInstances,
			"configuration": configuration, "durable_objects": map[string]string{"namespace_id": namespace}}, app); err != nil {
			return err
		}
		if app.Name != worker || !workerName.MatchString(app.ID) {
			return errors.New("another container application was created at Cloudflare")
		}
	}
	if app.ActiveRollout != "" {
		return errors.New("another rollout of the container is active")
	}
	if app.Configuration.Image != image {
		_, digest, _ := strings.Cut(image, "@")
		if err := api.call(ctx, http.MethodPost, applications+"/"+app.ID+"/rollouts", map[string]any{"strategy": "rolling", "step_percentage": 100,
			"target_configuration": configuration, "description": "Qualified release " + digest}, nil); err != nil {
			return err
		}
	}
	for range 31 {
		var now application
		if err := api.call(ctx, http.MethodGet, applications+"/"+app.ID, nil, &now); err != nil {
			return err
		}
		if now.ID != app.ID || now.Name != worker {
			return errors.New("the container application has changed")
		}
		if now.Configuration.Image == image && now.ActiveRollout == "" {
			_, _ = fmt.Fprintf(api.Log, "%s runs the container %s\n", worker, image)
			if existed {
				return activate(ctx)
			}
			return nil
		}
		if err := api.sleep(ctx, 10); err != nil {
			return err
		}
	}
	return errors.New("the rollout of the container did not finish")
}

// namespace is that of the container's class. The new version names it, otherwise Cloudflare is asked.
func (c *Container) namespace(ctx context.Context, api cloudflare, worker, class string, bindings []map[string]any) (string, error) {
	for _, binding := range bindings {
		if id, _ := binding["namespace_id"].(string); binding["name"] == c.Binding && binding["class_name"] == class && accountID.MatchString(id) {
			return id, nil
		}
	}
	var all []struct {
		ID, Script, Class string
		SQLite            bool `json:"use_sqlite"`
	}
	if err := api.call(ctx, http.MethodGet, "/workers/durable_objects/namespaces", nil, &all); err != nil {
		return "", err
	}
	var found []string
	for _, namespace := range all {
		if namespace.Script == worker && namespace.Class == class && namespace.SQLite {
			found = append(found, namespace.ID)
		}
	}
	if len(found) != 1 || !accountID.MatchString(found[0]) {
		return "", fmt.Errorf("expected one namespace of the class %s, found %d", class, len(found))
	}
	return found[0], nil
}

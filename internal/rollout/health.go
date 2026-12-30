package rollout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Observed is an Application as Argo CD reports it.
type Observed struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Spec struct {
		Project string `json:"project"`
	} `json:"spec"`
	Status struct {
		Sync struct {
			Status   string `json:"status"`
			Revision string `json:"revision"`
		} `json:"sync"`
		Health struct {
			Status string `json:"status"`
		} `json:"health"`
	} `json:"status"`
}

// Pending says what is still missing at a revision. It is empty once the rollout is complete.
//
// Every expected Application has to be there. Others cannot stand in for one of them, and have to be healthy as well:
// one that the revision has removed counts until Argo CD has deleted it.
func Pending(expected []Application, observed []Observed, revision string) []string {
	var result []string
	present := map[Application]bool{}
	for _, item := range observed {
		application := Application{item.Metadata.Namespace, item.Metadata.Name, item.Spec.Project}
		present[application] = true
		sync, health := item.Status.Sync, item.Status.Health.Status
		if revision == "" || sync.Revision != revision || sync.Status != "Synced" || health != "Healthy" {
			result = append(result, fmt.Sprintf("%s: %s, %s, %.8s", application, value(sync.Status), value(health), value(sync.Revision)))
		}
	}
	for _, application := range expected {
		if !present[application] {
			result = append(result, fmt.Sprintf("%s: missing in project %s", application, application.Project))
		}
	}
	if len(expected) == 0 {
		result = append(result, "no Application is expected")
	}
	return result
}

func value(text string) string {
	if text == "" {
		return "unknown"
	}
	return text
}

// Monitor reads the state from Argo CD.
type Monitor struct {
	// URL returns the list of all Applications to a GitHub token with the audience argocd-status.
	URL string
	// Identity requests that token, see forge.Client.
	Identity func(ctx context.Context, audience string) (string, error)
	// Transport is http.DefaultTransport if nil.
	Transport http.RoundTripper
	// Log receives a line whenever the state changes.
	Log io.Writer
	// Timeout and Interval are 25 minutes and 15 seconds if zero.
	Timeout, Interval time.Duration

	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

// audience is what the route in front of Argo CD accepts.
const audience = "argocd-status"

// ErrUnhealthy means that the rollout did not complete in time.
var ErrUnhealthy = errors.New("the rollout did not become healthy in time")

// Wait returns nil once every expected Application is synced and healthy at the revision. While Argo CD cannot be
// reached it keeps trying, because the rollout may be restarting the gateway in front of it.
//
// Newest returns the published revision. Argo CD only follows that one, so Wait also ends with nil once it is another: the
// rollout is over, and whoever has published the newer state looks after it.
func (m Monitor) Wait(ctx context.Context, expected []Application, revision string, newest func(context.Context) (string, error)) error {
	if m.now == nil {
		m.now = time.Now
	}
	if m.sleep == nil {
		m.sleep = sleep
	}
	if m.Timeout == 0 {
		m.Timeout = 25 * time.Minute
	}
	if m.Interval == 0 {
		m.Interval = 15 * time.Second
	}
	deadline, last := m.now().Add(m.Timeout), ""
	for {
		var state string
		observed, err := m.read(ctx)
		if err != nil {
			state = "unreachable: " + err.Error()
		} else {
			state = strings.Join(Pending(expected, observed, revision), "\n         ")
		}
		if state != last || state == "" {
			line := state
			if line == "" {
				line = fmt.Sprintf("all %d applications are healthy", len(expected))
			}
			_, _ = fmt.Fprintln(m.Log, m.now().Format(time.TimeOnly), line)
			last = state
		}
		if state == "" {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// Without an answer, the next round asks again.
		if current, err := newest(ctx); err == nil && current != revision {
			_, _ = fmt.Fprintln(m.Log, m.now().Format(time.TimeOnly), fmt.Sprintf("%.8s was published meanwhile and replaces %.8s", current, revision))
			return nil
		}
		if m.now().After(deadline) {
			return fmt.Errorf("%w: %s", ErrUnhealthy, state)
		}
		if err := m.sleep(ctx, m.Interval); err != nil {
			return err
		}
	}
}

func sleep(ctx context.Context, duration time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(duration):
		return nil
	}
}

func (m Monitor) read(ctx context.Context) ([]Observed, error) {
	token, err := m.Identity(ctx, audience)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, m.URL, nil)
	if err != nil || request.URL.Scheme != "https" {
		return nil, errors.New("invalid address")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client := http.Client{Transport: m.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		// The error of net/http names the private address.
		return nil, errors.New("no connection")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", response.StatusCode)
	}
	var list struct {
		Items []Observed `json:"items"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<20)).Decode(&list); err != nil {
		return nil, errors.New("unexpected response")
	}
	return list.Items, nil
}

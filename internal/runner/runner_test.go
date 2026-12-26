package runner

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-github/v94/github"
)

// hub is a GitHub with one repository and one run.
type hub struct {
	variables map[string]string
	jobs      []map[string]any
	stuck     bool
	cancelled bool
	writes    []string
}

func (h *hub) RoundTrip(r *http.Request) (*http.Response, error) {
	answer := httptest.NewRecorder()
	path := strings.TrimPrefix(r.URL.Path, "/repos/sphr2k/app/actions")
	body := map[string]any{}
	if r.Body != nil {
		text, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(text, &body)
	}
	if r.Method != http.MethodGet {
		h.writes = append(h.writes, strings.TrimSpace(r.Method+" "+path))
	}
	reply := func(status int, value any) {
		answer.WriteHeader(status)
		_ = json.NewEncoder(answer).Encode(value)
	}
	switch {
	case r.Method == http.MethodGet && path == "/variables":
		var list []map[string]string
		for _, name := range slices.Sorted(maps.Keys(h.variables)) {
			list = append(list, map[string]string{"name": name, "value": h.variables[name]})
		}
		reply(200, map[string]any{"total_count": len(list), "variables": list})
	case r.Method == http.MethodPost && path == "/variables":
		h.variables[body["name"].(string)] = body["value"].(string)
		reply(201, nil)
	case r.Method == http.MethodPatch:
		h.variables[strings.TrimPrefix(path, "/variables/")] = body["value"].(string)
		reply(204, nil)
	case path == "/runs":
		// The run is in both lists if it moves on between the two requests.
		reply(200, map[string]any{"workflow_runs": []any{map[string]any{"id": 7, "name": "CI", "html_url": "https://run"}}})
	case path == "/runs/7/jobs":
		reply(200, map[string]any{"jobs": h.jobs})
	case path == "/runs/7/cancel":
		h.cancelled = !h.stuck
		reply(202, map[string]any{})
	case path == "/runs/7/rerun-failed-jobs":
		reply(201, map[string]any{})
	case path == "/runs/7":
		reply(200, map[string]any{"id": 7, "status": map[bool]string{true: "completed", false: "in_progress"}[h.cancelled]})
	default:
		reply(404, map[string]any{"message": path})
	}
	result := answer.Result()
	result.Request = r
	return result, nil
}

func start(t *testing.T, variables map[string]string, jobs ...map[string]any) (*hub, Repository) {
	t.Helper()
	h := &hub{variables: variables, jobs: jobs}
	api, err := github.NewClient(github.WithTransport(h))
	if err != nil {
		t.Fatal(err)
	}
	return h, Repository{API: api, Owner: "sphr2k", Name: "app"}
}

func job(status, label string) map[string]any {
	return map[string]any{"name": status, "status": status, "labels": []string{label}}
}

func TestUseWritesOnlyWhatDiffers(t *testing.T) {
	h, repository := start(t, map[string]string{"RUNNER_SMALL": "runcloud-standard-2", "RUNNER_LARGE": "other", "ANOTHER": "stays"})
	if provider, err := repository.Provider(t.Context()); err != nil || provider != "mixed" {
		t.Errorf("got %q, %v", provider, err)
	}
	if err := repository.Use(t.Context(), "runcloud"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"PATCH /variables/RUNNER_LARGE", "POST /variables", "POST /variables", "POST /variables"}; !slices.Equal(h.writes, want) {
		t.Errorf("got %q", h.writes)
	}
	want := map[string]string{"RUNNER_SMALL": "runcloud-standard-2", "RUNNER_MEDIUM": "runcloud-standard-4", "RUNNER_LARGE": "runcloud-standard-8",
		"RUNNER_XLARGE": "runcloud-standard-16", "RUNNER_PROVIDER": "runcloud", "ANOTHER": "stays"}
	if !maps.Equal(h.variables, want) {
		t.Errorf("got %v", h.variables)
	}
	if provider, err := repository.Provider(t.Context()); err != nil || provider != "runcloud" {
		t.Errorf("got %q, %v", provider, err)
	}
	if err := repository.Use(t.Context(), "other"); err == nil {
		t.Error("accepted an unknown provider")
	}
	if _, repository := start(t, map[string]string{"ANOTHER": "x"}); true {
		if provider, err := repository.Provider(t.Context()); err != nil || provider != "" {
			t.Errorf("got %q, %v", provider, err)
		}
	}
}

func TestOnlyARunThatWaitsForAnotherProviderIsRestarted(t *testing.T) {
	for name, test := range map[string]struct {
		jobs   []map[string]any
		waits  bool
		result string
	}{
		"waits":                  {[]map[string]any{job("completed", "x"), job("queued", "groundbox-2vcpu")}, true, ""},
		"waits for this one":     {[]map[string]any{job("queued", "runcloud-standard-2")}, false, ""},
		"another job is working": {[]map[string]any{job("in_progress", "ubuntu-24.04"), job("queued", "groundbox-2vcpu")}, true, "left alone"},
	} {
		h, repository := start(t, nil, test.jobs...)
		runs, err := repository.Waiting(t.Context(), "runcloud")
		if err != nil || (len(runs) == 1) != test.waits {
			t.Errorf("%s: got %+v, %v", name, runs, err)
			continue
		}
		if !test.waits {
			continue
		}
		if err := repository.Restart(t.Context(), runs[0]); test.result == "" && err != nil || test.result != "" && (err == nil || !strings.Contains(err.Error(), test.result)) {
			t.Errorf("%s: %v", name, err)
		}
		want := []string{"POST /runs/7/cancel", "POST /runs/7/rerun-failed-jobs"}
		if test.result != "" {
			want = nil
		}
		if !slices.Equal(h.writes, want) {
			t.Errorf("%s: %q", name, h.writes)
		}
	}
	h, repository := start(t, nil, job("queued", "groundbox-2vcpu"))
	h.stuck = true
	if err := repository.Restart(t.Context(), Waiting{ID: 7}); err == nil || slices.Contains(h.writes, "POST /runs/7/rerun-failed-jobs") {
		t.Errorf("restarted a run that has not stopped: %v, %q", err, h.writes)
	}
	if runs, err := repository.Waiting(t.Context(), ""); err != nil || len(runs) != 1 || fmt.Sprint(runs[0].Jobs) != "[queued (groundbox-2vcpu)]" {
		t.Errorf("got %+v, %v", runs, err)
	}
}

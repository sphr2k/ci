package stack

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/go-github/v94/github"
)

func TestDecide(t *testing.T) {
	const pull = `{"number":7,"merged_at":"2026-12-26T10:00:00Z","merge_commit_sha":"c","head":{"sha":"tip"}}`
	for name, test := range map[string]struct {
		pulls, runs string
		want        Mode
	}{
		"planned and merged": {"[" + pull + "]", `[{"conclusion":"failure"},{"conclusion":"success"}]`, Mode{Command: "apply", PullRequest: 7}},
		"pushed directly":    {"[]", "[]", Mode{Command: "plan"}},
		"not merged":         {`[{"number":7,"merge_commit_sha":"c","head":{"sha":"tip"}}]`, `[{"conclusion":"success"}]`, Mode{Command: "plan"}},
		"another merge":      {strings.Replace("["+pull+"]", `"c"`, `"d"`, 1), `[{"conclusion":"success"}]`, Mode{Command: "plan"}},
		"plan failed":        {"[" + pull + "]", `[{"conclusion":"failure"}]`, Mode{Command: "plan"}},
		"plan still running": {"[" + pull + "]", `[{"status":"in_progress"}]`, Mode{Command: "plan"}},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/repos/sphr2k/cloud/commits/c/pulls":
				_, _ = fmt.Fprint(w, test.pulls)
			case r.URL.Path == "/repos/sphr2k/cloud/actions/workflows/ci.yml/runs" && r.URL.Query().Get("head_sha") == "tip" && r.URL.Query().Get("event") == "pull_request" && r.URL.Query().Get("status") == "":
				_, _ = fmt.Fprintf(w, `{"workflow_runs":%s}`, test.runs)
			default:
				t.Errorf("%s: asked %s", name, r.URL)
			}
		}))
		api, err := github.NewClient(github.WithURLs(&server.URL, nil))
		if err != nil {
			t.Fatal(err)
		}
		got, err := Decide(t.Context(), api, "sphr2k/cloud", "c", "ci.yml")
		if err != nil || got.Command != test.want.Command || got.PullRequest != test.want.PullRequest || got.Reason == "" {
			t.Errorf("%s: got %+v, %v", name, got, err)
		}
		server.Close()
		if _, err := Decide(t.Context(), api, "sphr2k/cloud", "c", "ci.yml"); err == nil {
			t.Errorf("%s: decided without GitHub", name)
		}
	}
}

func TestReview(t *testing.T) {
	plan := func(outputs string, changes ...string) string {
		return `{"format_version":"1.2","resource_changes":[` + strings.Join(changes, ",") + `],"output_changes":{` + outputs + `}}`
	}
	resource := func(mode, kind, actions string) string {
		return `{"address":"` + kind + `.x","mode":"` + mode + `","type":"` + kind + `","change":{"actions":[` + actions + `]}}`
	}
	marker := resource("managed", "terraform_data", `"delete","create"`)
	for name, test := range map[string]struct {
		plan   string
		labels []string
		update bool
		want   string
	}{
		"nothing":               {plan(""), nil, true, ""},
		"marker of a release":   {plan("", marker, resource("managed", "a", `"no-op"`)), nil, true, ""},
		"change by a person":    {plan("", resource("managed", "a", `"update"`)), nil, false, ""},
		"change by an update":   {plan("", resource("managed", "a", `"update"`)), nil, true, "allow-changes"},
		"accepted change":       {plan("", resource("managed", "a", `"update"`)), []string{"allow-changes"}, true, ""},
		"output of an update":   {plan(`"x":{"actions":["update"]}`, marker), nil, true, "allow-changes"},
		"same output":           {plan(`"x":{"actions":["no-op"]}`, marker), nil, true, ""},
		"deletion":              {plan("", resource("managed", "a", `"delete"`)), nil, false, "a.x"},
		"replacement":           {plan("", resource("managed", "a", `"create","delete"`)), []string{"allow-changes"}, true, "allow-destroy"},
		"accepted deletion":     {plan("", resource("managed", "a", `"delete"`)), []string{"allow-destroy"}, false, ""},
		"deletion in an update": {plan("", resource("managed", "a", `"delete"`)), []string{"allow-destroy"}, true, "allow-changes"},
		"data source":           {plan("", resource("data", "a", `"delete"`)), nil, false, ""},
		"no plan":               {`{}`, nil, false, "no plan"},
		"no JSON":               {`x`, nil, false, "plan"},
	} {
		err := Review([]byte(test.plan), test.labels, test.update)
		if (err == nil) != (test.want == "") || err != nil && !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

const state = `{"version":4,"serial":12,"encrypted_data":"secret-content"}`

// bucket answers like R2: only the credentials of a directory reach it.
type bucket struct {
	objects map[string]string
	answers []int // answered first. 0 stores the object and loses the answer.
	seen    []string
}

func (b *bucket) RoundTrip(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	b.seen = append(b.seen, r.Method+" "+r.URL.Path)
	answer := httptest.NewRecorder()
	allowed := map[string]string{"GET": "reader", "PUT": "writer"}[r.Method]
	authorization := r.Header.Get("Authorization")
	if !strings.HasPrefix(authorization, "AWS4-HMAC-SHA256 Credential="+allowed+"/") || !strings.Contains(authorization, "/auto/s3/aws4_request") ||
		r.Header.Get("X-Amz-Security-Token") != "token-"+allowed {
		answer.WriteHeader(http.StatusForbidden)
		return answer.Result(), nil
	}
	if len(b.answers) > 0 {
		status := b.answers[0]
		b.answers = b.answers[1:]
		if status == 0 {
			b.objects[r.URL.Path] = string(body)
			return nil, errors.New("connection reset with secret-content")
		}
		answer.WriteHeader(status)
		return answer.Result(), nil
	}
	if r.Method == http.MethodPut {
		if _, exists := b.objects[r.URL.Path]; exists || r.Header.Get("If-None-Match") != "*" {
			answer.WriteHeader(http.StatusPreconditionFailed)
			return answer.Result(), nil
		}
		b.objects[r.URL.Path] = string(body)
		return answer.Result(), nil
	}
	text, exists := b.objects[r.URL.Path]
	if !exists {
		answer.WriteHeader(http.StatusNotFound)
	}
	_, _ = fmt.Fprint(answer, text)
	return answer.Result(), nil
}

func credentials(name string) map[string]string {
	return map[string]string{"AWS_ACCESS_KEY_ID": name, "AWS_SECRET_ACCESS_KEY": "key", "AWS_SESSION_TOKEN": "token-" + name}
}

func initialized(t *testing.T, key, endpoint string) string {
	t.Helper()
	root := t.TempDir()
	text := `{"backend":{"type":"s3","config":{"bucket":"tofu","key":"` + key + `","endpoints":{"s3":"` + endpoint + `"}}}}`
	if err := errors.Join(os.Mkdir(filepath.Join(root, ".terraform"), 0o700), os.WriteFile(filepath.Join(root, ".terraform/terraform.tfstate"), []byte(text), 0o600)); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestBackup(t *testing.T) {
	const endpoint = "https://account.r2.example.com"
	lease := func(context.Context) (map[string]string, error) { return credentials("writer"), nil }
	for name, test := range map[string]struct {
		answers []int
		works   bool
	}{
		"at once": {nil, true}, "read again": {[]int{503}, true}, "empty answer": {[]int{200}, false},
		"denied": {[]int{403}, false}, "always down": {[]int{500, 500, 500}, false},
	} {
		b := &bucket{objects: map[string]string{"/tofu/web/terraform.tfstate": state}, answers: test.answers}
		backup := Backup{Root: initialized(t, "web/terraform.tfstate", endpoint), Stack: "web", Transport: b, Wait: []time.Duration{0, 0}}
		copied, err := backup.Copy(t.Context(), credentials("reader"), lease)
		if (err == nil) != test.works {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil {
			if strings.Contains(err.Error(), "secret") {
				t.Errorf("%s: the error shows the state: %v", name, err)
			}
			continue
		}
		if !regexp.MustCompile(`^_backup/web/\d{8}T\d{6}Z-12\.tfstate$`).MatchString(copied) || b.objects["/tofu/"+copied] != state {
			t.Errorf("%s: got %s in %v", name, copied, b.objects)
		}
	}
	// The copy was written, but the answer got lost. The second attempt finds it.
	b := &bucket{objects: map[string]string{"/tofu/web/terraform.tfstate": state}}
	backup := Backup{Root: initialized(t, "web/terraform.tfstate", endpoint), Stack: "web", Transport: b, Wait: []time.Duration{0}}
	if _, err := backup.Copy(t.Context(), credentials("reader"), func(ctx context.Context) (map[string]string, error) {
		b.answers = []int{0}
		return lease(ctx)
	}); err != nil || len(b.seen) != 3 {
		t.Errorf("lost answer: %v, %q", err, b.seen)
	}
}

// A copy with this name that somebody else has written is not ours.
func TestBackupDoesNotTakeAnotherCopyForItsOwn(t *testing.T) {
	b := &bucket{objects: map[string]string{"/tofu/web/terraform.tfstate": state}}
	backup := Backup{Root: initialized(t, "web/terraform.tfstate", "https://r2.example.com"), Stack: "web", Transport: b, Wait: []time.Duration{0}}
	if _, err := backup.Copy(t.Context(), credentials("reader"), func(context.Context) (map[string]string, error) {
		b.answers = []int{http.StatusPreconditionFailed}
		return credentials("writer"), nil
	}); err == nil {
		t.Error("accepted")
	}
}

func TestBackupRefuses(t *testing.T) {
	for name, root := range map[string]string{
		"another stack":    initialized(t, "other/terraform.tfstate", "https://r2.example.com"),
		"no TLS":           initialized(t, "web/terraform.tfstate", "http://r2.example.com"),
		"path in the host": initialized(t, "web/terraform.tfstate", "https://r2.example.com/x"),
		"not initialized":  t.TempDir(),
	} {
		b := &bucket{objects: map[string]string{}}
		if _, err := (Backup{Root: root, Stack: "web", Transport: b}).Copy(t.Context(), credentials("reader"), nil); err == nil || len(b.seen) != 0 {
			t.Errorf("%s: %v, %q", name, err, b.seen)
		}
	}
	root := initialized(t, "web/terraform.tfstate", "https://r2.example.com")
	b := &bucket{objects: map[string]string{"/tofu/web/terraform.tfstate": `{"serial":"x"}`}}
	if _, err := (Backup{Root: root, Stack: "web", Transport: b}).Copy(t.Context(), credentials("reader"), nil); err == nil {
		t.Error("copied something that is no state")
	}
}

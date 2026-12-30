package deploy

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestHealth(t *testing.T) {
	mcp := func(tools ...string) Health {
		return Health{URL: "https://app.example/mcp", HeaderEnv: map[string]string{"X-Secret": "ACCESS_SECRET"}, MCP: &struct {
			Tools []string `json:"tools"`
		}{tools}}
	}
	const list = `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"one"},{"name":"two"}]}}`
	page := Health{URL: "https://app.example/"}
	metadata := Health{URL: "https://app.example/", Fields: map[string]string{"resource": "x", "servers": ""}}
	signed := Health{URL: "https://app.example/", Status: 403, Fields: map[string]string{"error": "invalid_signature"}}
	for name, test := range map[string]struct {
		health Health
		status int
		kind   string
		body   string
		works  bool
	}{
		"page":                  {page, 200, "", "text", true},
		"empty page":            {page, 200, "", "", false},
		"failing page":          {page, 500, "", "text", false},
		"fields":                {metadata, 200, "", `{"resource":"x","servers":["y"]}`, true},
		"other value":           {metadata, 200, "", `{"resource":"z","servers":["y"]}`, false},
		"empty list":            {metadata, 200, "", `{"resource":"x","servers":[]}`, false},
		"missing field":         {metadata, 200, "", `{"resource":"x"}`, false},
		"no JSON":               {metadata, 200, "", `text`, false},
		"expected refusal":      {signed, 403, "", `{"error":"invalid_signature"}`, true},
		"other refusal":         {signed, 403, "", `{"error":"blocked"}`, false},
		"no refusal":            {signed, 200, "", `{"error":"invalid_signature"}`, false},
		"tools":                 {mcp("one", "two"), 200, "application/json", list, true},
		"any tools":             {mcp(), 200, "application/json", list, true},
		"stream":                {mcp("two"), 200, "text/event-stream; charset=utf-8", "event: message\ndata: " + list + "\n\n", true},
		"missing tool":          {mcp("three"), 200, "application/json", list, false},
		"no tools":              {mcp(), 200, "application/json", `{"id":1,"result":{"tools":[]}}`, false},
		"MCP error":             {mcp(), 200, "application/json", `{"id":1,"error":{"code":1},"result":{"tools":[{"name":"one"}]}}`, false},
		"answer to another one": {mcp(), 200, "application/json", strings.Replace(list, `"id":1`, `"id":2`, 1), false},
	} {
		w := start(t)
		w.service = func(answer http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if called := strings.Contains(string(body), `"tools/list"`); called != (test.health.MCP != nil) || called != (r.Method == http.MethodPost) {
				t.Errorf("%s: got %s %s", name, r.Method, body)
			}
			if test.health.MCP != nil && r.Header.Get("X-Secret") != "access-secret" {
				t.Errorf("%s: the header is missing", name)
			}
			answer.Header().Set("Content-Type", test.kind)
			answer.WriteHeader(test.status)
			_, _ = fmt.Fprint(answer, test.body)
		}
		if err := test.health.check(t.Context(), w.environment()); (err == nil) != test.works {
			t.Errorf("%s: got %v", name, err)
		}
	}
	w := start(t)
	w.env["ACCESS_SECRET"] = ""
	if err := mcp().check(t.Context(), w.environment()); err == nil || !strings.Contains(err.Error(), "ACCESS_SECRET is missing") {
		t.Errorf("got %v", err)
	}
}

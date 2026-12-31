package forge

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sphr2k/ci/internal/forge/forgetest"
)

const (
	sts     = forgetest.Origin + "/v1/sts/"
	github  = `{"type":"github","request":{"scope":{"owner":"acme"}}}`
	api     = `{"type":"cloudflare-api","request":{"account":"a","ttl_seconds":1800}}`
	doppler = `{"type":"doppler","request":{"project":"cloud","config":"prd_web"}}`
	revoke  = "https://api.github.com/installation/token"
)

func r2(prefix string) string {
	return `{"type":"cloudflare-r2","request":{"account":"a","r2":{"bucket":"state","prefix":"` + prefix + `"}}}`
}

func newClient(server *forgetest.Server, change map[string]string) (*Client, *bytes.Buffer) {
	environment := forgetest.Environment()
	maps.Copy(environment, change)
	var log bytes.Buffer
	client := FromActions(func(name string) string { return environment[name] }, &log)
	client.Transport = server
	return client, &log
}

func TestLeasesExactlyWhatForgeListsAndMasksIt(t *testing.T) {
	server := &forgetest.Server{Grants: "[" + strings.Join([]string{r2("web/"), r2("_backup/web/"), doppler, api}, ",") + "]",
		Secrets: map[string]string{"PASS": "line1\nline2 100%\r\n", "OTHER": "x"}}
	client, log := newClient(server, map[string]string{"FORGE_STACK": "web"})
	values, err := client.Lease(t.Context(), Selection{R2Prefix: "web/", Secrets: []string{"PASS", "PASS"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"AWS_ACCESS_KEY_ID": "secret-access_key_id", "AWS_SECRET_ACCESS_KEY": "secret-secret_access_key",
		"AWS_SESSION_TOKEN": "secret-session_token", "CLOUDFLARE_API_TOKEN": "secret-token", "PASS": "line1\nline2 100%\r\n"}; !maps.Equal(values, want) {
		t.Errorf("got %q", values)
	}
	var got []string
	for _, r := range server.Requests(sts) {
		got = append(got, strings.Join([]string{r.Method, strings.TrimPrefix(r.URL, sts), r.Bearer, r.Stack, r.Body}, " "))
	}
	if want := []string{"GET grants jwt:forge-grants web ",
		`POST cloudflare/r2 jwt:forge-cloudflare-r2 web {"account":"a","r2":{"bucket":"state","prefix":"web/"}}`,
		`POST doppler/token jwt:forge-doppler web {"project":"cloud","config":"prd_web"}`,
		`POST cloudflare/token jwt:forge-cloudflare-api web {"account":"a","ttl_seconds":1800}`}; !slices.Equal(got, want) {
		t.Errorf("got requests\n%s", strings.Join(got, "\n"))
	}
	read := server.Requests("https://api.doppler.com/")
	if len(read) != 1 || !strings.HasSuffix(read[0].URL, "?config=prd_web&format=json&project=cloud&secrets=PASS") || read[0].Bearer != "secret-token" {
		t.Errorf("got %+v", read)
	}
	for _, r := range slices.Concat(read, server.Requests("https://runner.example/")) {
		if r.Stack != "" {
			t.Errorf("%s learns the stack", r.URL)
		}
	}
	for _, line := range []string{"line1", "line2 100%25", "secret-token", "secret-session_token"} {
		if !strings.Contains(log.String(), "::add-mask::"+line+"\n") {
			t.Errorf("%q is not masked", line)
		}
	}
}

func TestDopplerIsReadOnlyForNamedSecrets(t *testing.T) {
	server := &forgetest.Server{Grants: "[" + doppler + "," + api + "]", Secrets: map[string]string{"PASS": "a", "EMPTY": ""}}
	client, _ := newClient(server, nil)
	values, err := client.Lease(t.Context(), Selection{})
	if err != nil || len(values) != 1 || len(server.Requests(sts+"doppler")) != 0 {
		t.Errorf("got %v, %v", values, err)
	}
	if _, err := client.Secrets(t.Context(), []string{"PASS", "EMPTY", "ABSENT"}); err == nil || err.Error() != "Doppler: missing or empty: ABSENT, EMPTY" {
		t.Error(err)
	}
	if _, err := client.Secrets(t.Context(), []string{"PASS&config=other"}); err == nil {
		t.Error("accepted an invalid secret name")
	}
}

func TestReadsAWholeDopplerConfig(t *testing.T) {
	server := &forgetest.Server{Grants: "[" + doppler + "]", Secrets: map[string]string{"PASS": "a", "EMPTY": "", "DOPPLER_CONFIG": "prd_web"}}
	client, log := newClient(server, nil)
	values, err := client.Lease(t.Context(), Selection{AllSecrets: true})
	if err != nil || !maps.Equal(values, map[string]string{"PASS": "a"}) || !strings.Contains(log.String(), "::add-mask::a\n") {
		t.Errorf("got %v, %v", values, err)
	}
	if read := server.Requests("https://api.doppler.com/"); len(read) != 1 || strings.Contains(read[0].URL, "secrets=") {
		t.Errorf("got %+v", read)
	}
}

func TestRefusesAnUnclearOrEmptySelection(t *testing.T) {
	for name, test := range map[string]struct {
		grants    string
		selection Selection
	}{
		"nothing granted":         {"[]", Selection{}},
		"another type":            {"[" + api + "]", Selection{Types: []string{GitHub}}},
		"no R2 grant":             {"[" + api + "]", Selection{R2Prefix: "web/"}},
		"R2 of another directory": {"[" + api + "," + r2("other/") + "]", Selection{R2Prefix: "web/"}},
		"two of one type":         {"[" + r2("a/") + "," + r2("b/") + "]", Selection{}},
		"unknown type requested":  {"[" + api + "]", Selection{Types: []string{"unknown"}}},
		"unknown type granted":    {`[{"type":"new"}]`, Selection{}},
	} {
		server := &forgetest.Server{Grants: test.grants}
		client, _ := newClient(server, nil)
		if values, err := client.Lease(t.Context(), test.selection); err == nil {
			t.Errorf("%s: leased %v", name, values)
		}
		for _, r := range server.Requests(sts) {
			if r.Method == http.MethodPost {
				t.Errorf("%s: issued a credential at %s", name, r.URL)
			}
		}
	}
}

func TestRejectsABadContextAndShortLifetimes(t *testing.T) {
	for name, value := range map[string]string{"FORGE_ORIGIN": "http://forge.example", "ACTIONS_ID_TOKEN_REQUEST_URL": "http://runner.example/id",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN": ""} {
		server := &forgetest.Server{Grants: "[" + api + "]"}
		client, _ := newClient(server, map[string]string{name: value})
		if _, err := client.Lease(t.Context(), Selection{}); err == nil || len(server.Requests("")) != 0 {
			t.Errorf("%s=%q: %v", name, value, err)
		}
	}
	for _, origin := range []string{"https://forge.example/x", "https://user@forge.example", "https://forge.example:8443"} {
		client, _ := newClient(&forgetest.Server{Grants: "[" + api + "]"}, map[string]string{"FORGE_ORIGIN": origin})
		if _, err := client.Lease(t.Context(), Selection{}); err == nil {
			t.Errorf("accepted the origin %s", origin)
		}
	}
	client, _ := newClient(&forgetest.Server{Grants: "[" + api + "]", Lifetime: 30 * time.Second}, nil)
	if _, err := client.Lease(t.Context(), Selection{}); err == nil || !strings.Contains(err.Error(), "expire too soon") {
		t.Error(err)
	}
}

func TestOracleTokenIsBoundToANewKey(t *testing.T) {
	server := &forgetest.Server{Grants: `[{"type":"oracle"}]`}
	client, log := newClient(server, nil)
	values, err := client.Lease(t.Context(), Selection{})
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Token  string `json:"subject_token"`
		Public string `json:"public_key"`
	}
	if err := json.Unmarshal([]byte(server.Requests(sts + "oracle/token")[0].Body), &body); err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode([]byte(values["OCI_RESOURCE_PRINCIPAL_PRIVATE_PEM"]))
	private, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := base64.StdEncoding.DecodeString(body.Public)
	public, err := x509.ParsePKIXPublicKey(encoded)
	if err != nil || !private.(*rsa.PrivateKey).PublicKey.Equal(public) || body.Token != "jwt:oracle" {
		t.Errorf("the token is bound to another key: %v, %s", err, body.Token)
	}
	if values["OCI_RESOURCE_PRINCIPAL_RPST"] != "secret-token" || values["OCI_RESOURCE_PRINCIPAL_VERSION"] != "2.2" {
		t.Errorf("got %v", slices.Collect(maps.Keys(values)))
	}
	for line := range strings.Lines(values["OCI_RESOURCE_PRINCIPAL_PRIVATE_PEM"]) {
		if !strings.Contains(log.String(), "::add-mask::"+line) {
			t.Error("a line of the private key is not masked")
		}
	}
}

func TestWithRevokesTheGitHubTokenInAnyCase(t *testing.T) {
	failure := errors.New("work failed")
	for name, result := range map[string]error{"success": nil, "failure": failure} {
		server := &forgetest.Server{Grants: "[" + github + "]"}
		client, log := newClient(server, nil)
		ctx, cancel := context.WithCancel(t.Context())
		err := client.With(ctx, Selection{Types: []string{GitHub}}, func(values map[string]string) error {
			if values["GH_TOKEN"] != "secret-token" || len(server.Requests(revoke)) != 0 {
				t.Errorf("%s: got %v", name, values)
			}
			cancel() // The job is being cancelled.
			return result
		})
		if revoked := server.Requests(revoke); err != result || len(revoked) != 1 || revoked[0].Method != "DELETE" || revoked[0].Bearer != "secret-token" {
			t.Errorf("%s: %v, %+v", name, err, revoked)
		}
		if strings.Contains(log.String(), "::warning::") {
			t.Error(log.String())
		}
	}
	server := &forgetest.Server{Grants: "[" + github + "]", Answer: func(r forgetest.Request) *http.Response {
		if r.Method == http.MethodDelete {
			return forgetest.Response(500, "")
		}
		return nil
	}}
	client, log := newClient(server, nil)
	if err := client.With(t.Context(), Selection{}, func(map[string]string) error { return nil }); err != nil || !strings.Contains(log.String(), "::warning::") {
		t.Errorf("%v, %s", err, log)
	}
}

func TestWithRevokesTheCloudflareToken(t *testing.T) {
	server := &forgetest.Server{Grants: "[" + github + "," + api + "]"}
	client, log := newClient(server, nil)
	ended := func() (result []forgetest.Request) {
		for _, r := range server.Requests(sts + "cloudflare/token") {
			if r.Method == http.MethodDelete {
				result = append(result, r)
			}
		}
		return result
	}
	err := client.With(t.Context(), Selection{}, func(map[string]string) error {
		if len(ended()) != 0 {
			t.Error("revoked before the work")
		}
		return nil
	})
	if got := ended(); err != nil || len(got) != 1 || got[0].Bearer != "secret-token" || got[0].Body != "" || len(server.Requests(revoke)) != 1 {
		t.Errorf("%v, %+v", err, got)
	}
	if strings.Contains(log.String(), "::warning::") {
		t.Error(log.String())
	}
	server.Answer = func(r forgetest.Request) *http.Response {
		if r.Method == http.MethodDelete {
			return forgetest.Response(404, `{"error":"unknown_token"}`)
		}
		return nil
	}
	client.RevokeCloudflare(t.Context(), "secret-token")
	if !strings.Contains(log.String(), "::warning::The Cloudflare token stays valid until it expires (revocation: HTTP 404 unknown_token)") {
		t.Error(log.String())
	}
	before := len(server.Requests(""))
	if client.RevokeCloudflare(t.Context(), ""); len(server.Requests("")) != before {
		t.Error("sent a request without a token")
	}
}

func answer(response func() *http.Response) func(forgetest.Request) *http.Response {
	return func(r forgetest.Request) *http.Response {
		if strings.HasPrefix(r.URL, sts) {
			return response()
		}
		return nil
	}
}

func TestErrorsShowForgesReasonOnly(t *testing.T) {
	for want, response := range map[string]*http.Response{
		"Forge grants: HTTP 403 permission_denied": forgetest.Response(403, `{"error":"permission_denied","x":"canary"}`),
		"Forge grants: HTTP 500":                   forgetest.Response(500, `canary`),
		"Forge grants: HTTP 302":                   forgetest.Response(302, "", "Location", "https://canary.example/"),
		"Forge grants: unexpected response":        forgetest.Response(200, `canary`),
		"Forge grants: unreadable response":        forgetest.Response(200, strings.Repeat("a", maxResponse+1)),
	} {
		server := &forgetest.Server{Answer: answer(func() *http.Response { return response })}
		client, _ := newClient(server, nil)
		_, err := client.Lease(t.Context(), Selection{})
		if refused, ok := errors.AsType[*Denied](err); !ok || err.Error() != want || strings.HasPrefix(want, "Forge grants: HTTP") != (refused.Status != 0) {
			t.Errorf("got %v, want %s", err, want)
		}
		if len(server.Requests("https://canary")) != 0 {
			t.Error("followed a redirect with a credential")
		}
	}
}

func TestWaitsAsLongAsForgeAsks(t *testing.T) {
	for _, test := range []struct {
		retryAfter string
		refusals   int
		want       []time.Duration
		ok         bool
	}{
		{"90", 1, []time.Duration{90 * time.Second}, true},
		{"0", 1, []time.Duration{time.Second}, true},
		{"soon", 1, []time.Duration{5 * time.Second}, true},
		{"250", 9, []time.Duration{250 * time.Second, 250 * time.Second}, false},
	} {
		now, left, waits := time.Now(), test.refusals, []time.Duration(nil)
		server := &forgetest.Server{Grants: "[" + api + "]"}
		server.Answer = func(r forgetest.Request) *http.Response {
			if r.URL != sts+"grants" || left == 0 {
				return nil
			}
			left--
			return forgetest.Response(429, `{"error":"rate_limited"}`, "Retry-After", test.retryAfter)
		}
		client, _ := newClient(server, nil)
		client.now = func() time.Time { return now }
		client.sleep = func(_ context.Context, duration time.Duration) error {
			now, waits = now.Add(duration), append(waits, duration)
			return nil
		}
		server.Lifetime = time.Hour
		_, err := client.Lease(t.Context(), Selection{})
		if !slices.Equal(waits, test.want) || (err == nil) != test.ok {
			t.Errorf("Retry-After %q: waited %v, %v", test.retryAfter, waits, err)
		}
		// A GitHub token lives only for minutes, so every attempt needs its own.
		if asked := server.Requests("https://runner.example/"); len(asked) < len(waits)+1 {
			t.Errorf("Retry-After %q: %d tokens for %d attempts", test.retryAfter, len(asked), len(waits)+1)
		}
	}
}

func TestExportCannotBeEscaped(t *testing.T) {
	file := filepath.Join(t.TempDir(), "env")
	if err := Export(file, map[string]string{"B": "line1\nEOF\nEVIL=1", "A": "1"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`\AA<<(EOF_\w{26})\n1\n(EOF_\w{26})\nB<<(EOF_\w{26})\nline1\nEOF\nEVIL=1\n(EOF_\w{26})\n\z`).FindSubmatch(data)
	if match == nil || !bytes.Equal(match[1], match[2]) || !bytes.Equal(match[3], match[4]) || bytes.Equal(match[1], match[3]) {
		t.Errorf("got %q", data)
	}
	if err := Export(file, map[string]string{"A=1\nB": ""}); err == nil {
		t.Error("accepted an invalid name")
	}
}

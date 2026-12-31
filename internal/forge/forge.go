// Package forge leases the credentials that the Forge policy grants a GitHub Actions job. Forge lists the grants, so a
// job never repeats its rights. There is no fallback to static credentials.
package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Types of credentials, as Forge names them.
const (
	GitHub        = "github"
	Doppler       = "doppler"
	Oracle        = "oracle"
	CloudflareAPI = "cloudflare-api"
	CloudflareR2  = "cloudflare-r2"
)

// exchanges has the path of each exchange and the variable for each value it returns.
var exchanges = map[string]struct {
	path      string
	variables map[string]string
}{
	GitHub:        {"github/token", map[string]string{"token": "GH_TOKEN"}},
	Doppler:       {"doppler/token", map[string]string{"token": "DOPPLER_TOKEN"}},
	Oracle:        {"oracle/token", map[string]string{"token": "OCI_RESOURCE_PRINCIPAL_RPST"}},
	CloudflareAPI: {"cloudflare/token", map[string]string{"token": "CLOUDFLARE_API_TOKEN"}},
	CloudflareR2: {"cloudflare/r2", map[string]string{"access_key_id": "AWS_ACCESS_KEY_ID",
		"secret_access_key": "AWS_SECRET_ACCESS_KEY", "session_token": "AWS_SESSION_TOKEN"}},
}

const (
	maxResponse = 1 << 20
	// Many update pull requests at once can use up Forge's tokens for minutes.
	maxWait = 10 * time.Minute
	// A credential has to outlive the step that uses it.
	minLifetime = time.Minute
)

var (
	originPattern = regexp.MustCompile(`^https://[A-Za-z0-9.-]+$`)
	reasonPattern = regexp.MustCompile(`"error":\s*"([a-z_]{1,64})"`)
	namePattern   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Denied is a failed request. It never contains a credential, a response or an address.
type Denied struct {
	// Request says what was asked for.
	Request string
	// Reason is a status with Forge's code for it, or the kind of failure.
	Reason string
	// Status is the HTTP status, or 0 without a response.
	Status int

	retryAfter time.Duration
}

func (d *Denied) Error() string { return d.Request + ": " + d.Reason }

func denied(request, reason string) error { return &Denied{Request: request, Reason: reason} }

// Client acts for one job.
type Client struct {
	// Origin is the HTTPS origin of Forge.
	Origin string
	// Stack names the OpenTofu stack of the job. All stacks share one caller workflow.
	Stack string
	// TokenURL and TokenSecret request the job's GitHub token. The job needs id-token: write.
	TokenURL, TokenSecret string
	// Commands receives the workflow commands that hide values from the log. It has to be the stdout of a step.
	Commands io.Writer
	// Transport is http.DefaultTransport if nil.
	Transport http.RoundTripper

	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

// FromActions returns the client of the running job.
func FromActions(getenv func(string) string, commands io.Writer) *Client {
	return &Client{Origin: getenv("FORGE_ORIGIN"), Stack: getenv("FORGE_STACK"), Commands: commands,
		TokenURL: getenv("ACTIONS_ID_TOKEN_REQUEST_URL"), TokenSecret: getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")}
}

func (c *Client) time() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Client) wait(ctx context.Context, duration time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, duration)
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type request struct {
	label, method, url, bearer string
	header                     map[string]string
	body                       any
}

// call sends one request and decodes the answer into result, unless that is nil. It follows no redirect, because the
// credential would go along.
func (c *Client) call(ctx context.Context, r request, result any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var body io.Reader
	method := http.MethodGet
	if r.body != nil {
		data, err := json.Marshal(r.body)
		if err != nil {
			return denied(r.label, "invalid request")
		}
		method, body = http.MethodPost, bytes.NewReader(data)
	}
	if r.method != "" {
		method = r.method
	}
	message, err := http.NewRequestWithContext(ctx, method, r.url, body)
	if err != nil {
		return denied(r.label, "invalid request")
	}
	message.Header.Set("Authorization", "Bearer "+r.bearer)
	message.Header.Set("Content-Type", "application/json")
	for name, value := range r.header {
		message.Header.Set(name, value)
	}
	client := http.Client{Transport: c.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(message)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return denied(r.label, "timeout")
		}
		return denied(r.label, "no connection")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return refusal(r.label, response)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponse+1))
	if err != nil || len(data) > maxResponse {
		return denied(r.label, "unreadable response")
	}
	if result != nil && json.Unmarshal(data, result) != nil {
		return denied(r.label, "unexpected response")
	}
	return nil
}

func refusal(label string, response *http.Response) error {
	result := &Denied{Request: label, Reason: fmt.Sprintf("HTTP %d", response.StatusCode), Status: response.StatusCode}
	// Forge explains a refusal with a fixed code such as permission_denied. Nothing else of the response is shown.
	data, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	if reason := reasonPattern.FindSubmatch(data); reason != nil {
		result.Reason += " " + string(reason[1])
	}
	if response.StatusCode == http.StatusTooManyRequests {
		result.retryAfter = 5 * time.Second
		if seconds, err := strconv.ParseUint(response.Header.Get("Retry-After"), 10, 16); err == nil {
			result.retryAfter = max(1, time.Duration(seconds)) * time.Second
		}
	}
	return result
}

// Identity requests the job's GitHub token for one audience.
func (c *Client) Identity(ctx context.Context, audience string) (string, error) {
	const label = "GitHub identity"
	target, err := url.Parse(c.TokenURL)
	if err != nil || target.Scheme != "https" || c.TokenSecret == "" {
		return "", denied(label, "the job needs id-token: write")
	}
	query := target.Query()
	query.Set("audience", audience)
	target.RawQuery = query.Encode()
	var token struct{ Value string }
	if err := c.call(ctx, request{label: label, url: target.String(), bearer: c.TokenSecret}, &token); err != nil {
		return "", err
	}
	if token.Value == "" {
		return "", denied(label, "unexpected response")
	}
	return token.Value, nil
}

// sts asks Forge and waits as long as Forge says when its tokens are used up.
func (c *Client) sts(ctx context.Context, path, audience string, body, result any) error {
	if !originPattern.MatchString(c.Origin) {
		return denied("Forge", "invalid origin")
	}
	header := map[string]string{}
	if c.Stack != "" {
		header["Forge-Stack"] = c.Stack
	}
	deadline := c.time().Add(maxWait)
	for {
		token, err := c.Identity(ctx, "forge-"+audience)
		if err != nil {
			return err
		}
		err = c.call(ctx, request{label: "Forge " + audience, url: c.Origin + "/v1/sts/" + path, bearer: token, header: header, body: body}, result)
		refused, ok := errors.AsType[*Denied](err)
		if !ok || refused.retryAfter == 0 || c.time().Add(refused.retryAfter).After(deadline) {
			return err
		}
		if err := c.wait(ctx, refused.retryAfter); err != nil {
			return err
		}
	}
}

type grant struct {
	Type    string          `json:"type"`
	Request json.RawMessage `json:"request"`
}

func (g grant) r2Prefix() string {
	var body struct{ R2 struct{ Prefix string } }
	if json.Unmarshal(g.Request, &body) != nil {
		return ""
	}
	return body.R2.Prefix
}

// Selection limits a lease to some of the job's grants. The zero value takes all of them, except Doppler.
type Selection struct {
	Types []string
	// R2Prefix selects the R2 grant for one directory.
	R2Prefix string
	// Secrets are read from the granted Doppler config. The Doppler token itself is not returned.
	Secrets []string
	// AllSecrets reads the whole granted Doppler config instead, for a job that only passes it on.
	AllSecrets bool
}

func (c *Client) grants(ctx context.Context, s Selection) ([]grant, error) {
	const label = "Forge grants"
	for _, kind := range s.Types {
		if _, known := exchanges[kind]; !known {
			return nil, denied(label, fmt.Sprintf("unknown credential type %q", kind))
		}
	}
	var listing struct{ Grants []grant }
	if err := c.sts(ctx, "grants", "grants", nil, &listing); err != nil {
		return nil, err
	}
	var held []grant
	seen := map[string]bool{}
	for _, g := range listing.Grants {
		if len(s.Types) > 0 && !slices.Contains(s.Types, g.Type) || s.R2Prefix != "" && g.Type == CloudflareR2 && g.r2Prefix() != s.R2Prefix {
			continue
		}
		if _, known := exchanges[g.Type]; !known {
			return nil, denied(label, "a grant has a type that this client does not know")
		}
		// They would overwrite each other's variables.
		if seen[g.Type] {
			return nil, denied(label, "several grants of one type, select one by type or R2 prefix")
		}
		seen[g.Type] = true
		held = append(held, g)
	}
	switch {
	case len(held) == 0:
		return nil, denied(label, "the job is granted nothing of the requested kind")
	case s.R2Prefix != "" && !seen[CloudflareR2]:
		return nil, denied(label, "no R2 grant for "+s.R2Prefix)
	}
	return held, nil
}

func (c *Client) exchange(ctx context.Context, g grant) (map[string]string, error) {
	label := "Forge " + g.Type
	values := map[string]string{}
	var body any = g.Request
	if g.Type == Oracle {
		key, err := c.oracleKey(ctx)
		if err != nil {
			return nil, err
		}
		body = key.request
		values["OCI_RESOURCE_PRINCIPAL_VERSION"] = "2.2"
		values["OCI_RESOURCE_PRINCIPAL_PRIVATE_PEM"] = key.private
	}
	var issued map[string]any
	if err := c.sts(ctx, exchanges[g.Type].path, g.Type, body, &issued); err != nil {
		return nil, err
	}
	for field, variable := range exchanges[g.Type].variables {
		value, _ := issued[field].(string)
		if value == "" {
			return nil, denied(label, "the response lacks "+field)
		}
		c.Mask(value)
		values[variable] = value
	}
	expires, _ := issued["expires_at"].(string)
	expiry, err := time.Parse(time.RFC3339, expires)
	if err != nil {
		return nil, denied(label, "the response lacks expires_at")
	}
	if !expiry.After(c.time().Add(minLifetime)) {
		return nil, denied(label, "the credentials expire too soon")
	}
	return values, nil
}

// Lease exchanges the job's grants for environment variables. Doppler is only read if secrets are named.
func (c *Client) Lease(ctx context.Context, s Selection) (map[string]string, error) {
	held, err := c.grants(ctx, s)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for _, g := range held {
		var issued map[string]string
		switch {
		case g.Type != Doppler:
			issued, err = c.exchange(ctx, g)
		case s.AllSecrets:
			issued, err = c.doppler(ctx, g, nil)
		case len(s.Secrets) > 0:
			issued, err = c.doppler(ctx, g, s.Secrets)
		}
		if err != nil {
			return nil, err
		}
		for name, value := range issued {
			if _, exists := values[name]; exists {
				return nil, denied("Forge", "two values for "+name)
			}
			values[name] = value
		}
	}
	return values, nil
}

// Secrets reads the named secrets of the granted Doppler config.
func (c *Client) Secrets(ctx context.Context, names []string) (map[string]string, error) {
	held, err := c.grants(ctx, Selection{Types: []string{Doppler}})
	if err != nil {
		return nil, err
	}
	return c.doppler(ctx, held[0], names)
}

// doppler reads the named secrets, or all of the config without names.
func (c *Client) doppler(ctx context.Context, g grant, names []string) (map[string]string, error) {
	names = slices.Compact(slices.Sorted(slices.Values(names)))
	for _, name := range names {
		if !namePattern.MatchString(name) {
			return nil, denied("Doppler", fmt.Sprintf("invalid secret name %q", name))
		}
	}
	var config struct{ Project, Config string }
	if err := json.Unmarshal(g.Request, &config); err != nil || config.Project == "" || config.Config == "" {
		return nil, denied("Doppler", "the grant names no config")
	}
	token, err := c.exchange(ctx, g)
	if err != nil {
		return nil, err
	}
	query := url.Values{"project": {config.Project}, "config": {config.Config}, "format": {"json"}}
	if len(names) > 0 {
		query.Set("secrets", strings.Join(names, ","))
	}
	var found map[string]any
	if err := c.call(ctx, request{label: "Doppler", url: "https://api.doppler.com/v3/configs/config/secrets/download?" + query.Encode(),
		bearer: token["DOPPLER_TOKEN"]}, &found); err != nil {
		return nil, err
	}
	if len(names) == 0 {
		for name, value := range found {
			// Doppler adds DOPPLER_PROJECT and the like to every config.
			if text, _ := value.(string); text != "" && !strings.HasPrefix(name, "DOPPLER_") {
				names = append(names, name)
			}
		}
	}
	values := map[string]string{}
	var missing []string
	for _, name := range names {
		value, _ := found[name].(string)
		if value == "" {
			missing = append(missing, name)
			continue
		}
		c.Mask(value)
		values[name] = value
	}
	if len(missing) > 0 {
		return nil, denied("Doppler", "missing or empty: "+strings.Join(missing, ", "))
	}
	return values, nil
}

// With leases for one piece of work and revokes the tokens afterwards, also if the work fails or is cancelled.
func (c *Client) With(ctx context.Context, s Selection, work func(map[string]string) error) error {
	values, err := c.Lease(ctx, s)
	if err != nil {
		return err
	}
	defer func() {
		c.revoke(ctx, "GitHub", "https://api.github.com/installation/token", values["GH_TOKEN"])
		c.RevokeCloudflare(ctx, values["CLOUDFLARE_API_TOKEN"])
	}()
	return work(values)
}

// RevokeCloudflare ends a leased Cloudflare API token. Cloudflare lets no token delete itself, so Forge does it.
func (c *Client) RevokeCloudflare(ctx context.Context, token string) {
	c.revoke(ctx, "Cloudflare", c.Origin+"/v1/sts/"+exchanges[CloudflareAPI].path, token)
}

// revoke ends a token, also in a cancelled job. The other types cannot be revoked. A failure is only a warning, because
// the token expires.
func (c *Client) revoke(ctx context.Context, name, url, token string) {
	if token == "" {
		return
	}
	err := c.call(context.WithoutCancel(ctx), request{label: "revocation", method: http.MethodDelete, url: url, bearer: token}, nil)
	if err != nil {
		_, _ = fmt.Fprintf(c.Commands, "::warning::The %s token stays valid until it expires (%v)\n", name, err)
	}
}

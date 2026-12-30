package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	cloudflareAPI = "https://api.cloudflare.com/client/v4/accounts/"
	// Cloudflare refuses the default agent of some languages.
	userAgent = "cictl"
)

var accountID = regexp.MustCompile(`^[a-f0-9]{32}$`)

// cloudflare is the API for one account, with the token in CLOUDFLARE_API_TOKEN.
type cloudflare struct {
	Environment
	account string
}

func (e Environment) cloudflare(account string) (cloudflare, error) {
	if !accountID.MatchString(account) {
		return cloudflare{}, errors.New("invalid Cloudflare account")
	}
	return cloudflare{e, account}, nil
}

// apiError names the request and Cloudflare's codes. It leaves out the messages, because they can quote the request, which
// contains secrets.
type apiError struct {
	method, path string
	status       int
	codes        []int
}

func (e apiError) Error() string {
	text := fmt.Sprintf("Cloudflare %s %s: HTTP %d", e.method, e.path, e.status)
	if len(e.codes) > 0 {
		text += fmt.Sprintf(", codes %v", e.codes)
	}
	return text
}

func (c cloudflare) call(ctx context.Context, method, path string, body, result any) error {
	var text []byte
	if body != nil {
		var err error
		if text, err = json.Marshal(body); err != nil {
			return err
		}
	}
	return c.send(ctx, method, path, "application/json", c.Getenv("CLOUDFLARE_API_TOKEN"), text, result)
}

func (c cloudflare) send(ctx context.Context, method, path, contentType, token string, body []byte, result any) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, cloudflareAPI+c.account+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("User-Agent", userAgent)
	response, err := (&http.Client{Transport: c.Transport}).Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(response.Body, maxFile))
	if err != nil {
		return err
	}
	var envelope struct {
		Success bool
		Errors  []struct{ Code int }
		Result  json.RawMessage
	}
	parsed := json.Unmarshal(answer, &envelope)
	if response.StatusCode < 200 || response.StatusCode > 299 || parsed != nil || !envelope.Success || len(envelope.Errors) > 0 {
		failed := apiError{method: method, path: strings.SplitN(path, "?", 2)[0], status: response.StatusCode}
		for _, item := range envelope.Errors {
			failed.codes = append(failed.codes, item.Code)
		}
		return failed
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(envelope.Result, result); err != nil {
		return fmt.Errorf("unexpected answer from Cloudflare to %s %s", method, path)
	}
	return nil
}

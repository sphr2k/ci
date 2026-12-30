// Package s3 sends single requests to S3-compatible storage.
package s3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// Client repeats a request that got no answer or a server error.
type Client struct {
	Credentials aws.Credentials
	// Transport is http.DefaultTransport if nil. Wait has the pauses before a request is repeated.
	Transport http.RoundTripper
	Wait      []time.Duration
}

// Error is an answer other than success. It never contains the answer itself.
type Error struct{ Status int }

func (e Error) Error() string { return fmt.Sprintf("HTTP %d", e.Status) }

// Send returns the body of a successful answer. Header can be nil.
func (c Client) Send(ctx context.Context, method, url string, header map[string]string, body []byte) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		answer, status, err := c.once(ctx, method, url, header, body)
		switch {
		case err == nil && status >= 200 && status < 300:
			return answer, nil
		// A repeated request finds the object that the first one wrote, although its answer was lost.
		case err == nil && status == http.StatusPreconditionFailed && attempt > 0:
			return nil, nil
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err == nil && (status < 500 || attempt == len(c.Wait)):
			return nil, Error{status}
		case attempt == len(c.Wait):
			return nil, fmt.Errorf("no answer")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(c.Wait[attempt]):
		}
	}
}

func (c Client) once(ctx context.Context, method, url string, header map[string]string, body []byte) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	hash := sha256.Sum256(body)
	digest := hex.EncodeToString(hash[:])
	request.Header.Set("X-Amz-Content-Sha256", digest)
	for name, value := range header {
		request.Header.Set(name, value)
	}
	if err := v4.NewSigner().SignHTTP(ctx, c.Credentials, request, digest, "s3", "auto", time.Now()); err != nil {
		return nil, 0, err
	}
	client := http.Client{Transport: c.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(response.Body)
	return answer, response.StatusCode, err
}

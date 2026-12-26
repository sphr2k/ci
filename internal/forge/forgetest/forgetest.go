// Package forgetest answers like GitHub, Forge and Doppler, without a network or a real grant.
package forgetest

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Origin is the address of the fake Forge.
const Origin = "https://forge.example"

// Request is one request that reached the fake.
type Request struct {
	Method, URL, Bearer, Stack string
	Body                       string
}

// Server is the transport of a client under test.
type Server struct {
	// Grants is the JSON list that Forge returns.
	Grants string
	// Secrets is the content of the Doppler config.
	Secrets map[string]string
	// Lifetime of issued credentials, 15 minutes if zero.
	Lifetime time.Duration
	// Answer replaces the answer to a request if it returns one.
	Answer func(Request) *http.Response

	mu       sync.Mutex
	requests []Request
}

// Environment is what a job with id-token: write has.
func Environment() map[string]string {
	return map[string]string{"FORGE_ORIGIN": Origin, "ACTIONS_ID_TOKEN_REQUEST_URL": "https://runner.example/id?v=1",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN": "runner"}
}

// Requests returns what reached the fake at an address that starts with the prefix.
func (s *Server) Requests(prefix string) (result []Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.requests {
		if strings.HasPrefix(r.URL, prefix) {
			result = append(result, r)
		}
	}
	return result
}

// Response builds an answer.
func Response(status int, body string, header ...string) *http.Response {
	result := &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
	for i := 0; i+1 < len(header); i += 2 {
		result.Header.Set(header[i], header[i+1])
	}
	return result
}

// RoundTrip implements http.RoundTripper.
func (s *Server) RoundTrip(message *http.Request) (*http.Response, error) {
	if err := message.Context().Err(); err != nil {
		return nil, err
	}
	r := Request{Method: message.Method, URL: message.URL.String(), Stack: message.Header.Get("Forge-Stack"),
		Bearer: strings.TrimPrefix(message.Header.Get("Authorization"), "Bearer ")}
	if message.Body != nil {
		data, err := io.ReadAll(message.Body)
		if err != nil {
			return nil, err
		}
		r.Body = string(data)
	}
	s.mu.Lock()
	s.requests = append(s.requests, r)
	s.mu.Unlock()
	if s.Answer != nil {
		if response := s.Answer(r); response != nil {
			return response, nil
		}
	}
	lifetime := s.Lifetime
	if lifetime == 0 {
		lifetime = 15 * time.Minute
	}
	issued := map[string]string{"expires_at": time.Now().Add(lifetime).UTC().Format(time.RFC3339)}
	var result any = issued
	switch path := strings.TrimPrefix(r.URL, Origin+"/v1/sts/"); {
	case strings.HasPrefix(r.URL, "https://runner.example/"):
		result = map[string]string{"value": "jwt:" + message.URL.Query().Get("audience")}
	case strings.HasPrefix(r.URL, "https://api.doppler.com/"):
		result = s.Secrets
	case r.Method == http.MethodDelete:
		return Response(http.StatusNoContent, ""), nil
	case path == "grants":
		return Response(http.StatusOK, `{"grants":`+s.Grants+`}`), nil
	case path == "cloudflare/r2":
		for _, name := range []string{"access_key_id", "secret_access_key", "session_token"} {
			issued[name] = "secret-" + name
		}
	case path != r.URL:
		issued["token"] = "secret-token"
	default:
		return Response(http.StatusNotFound, ""), nil
	}
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(result); err != nil {
		return nil, err
	}
	return Response(http.StatusOK, body.String()), nil
}

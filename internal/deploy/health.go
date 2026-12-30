package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Health is one request that shows that a service works.
type Health struct {
	URL string `json:"url"`
	// Status is 200 if it is 0.
	Status int `json:"status"`
	// Fields must be in the JSON answer. An empty value only requires that the field is there and not empty.
	Fields map[string]string `json:"fields"`
	// HeaderEnv maps headers to the environment variables with their values, because those can be secret.
	HeaderEnv map[string]string `json:"headerEnv"`
	// MCP asks an MCP server for its tools instead. It has to have at least the named ones.
	MCP *struct {
		Tools []string `json:"tools"`
	} `json:"mcp"`
}

func (h Health) check(ctx context.Context, e Environment) error {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	method, body := http.MethodGet, ""
	if h.MCP != nil {
		method, body = http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	}
	request, err := http.NewRequestWithContext(ctx, method, h.URL, strings.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", userAgent)
	if h.MCP != nil {
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
	}
	for header, variable := range h.HeaderEnv {
		value := e.Getenv(variable)
		if value == "" {
			return fmt.Errorf("%s is missing for the health check", variable)
		}
		request.Header.Set(header, value)
	}
	client := http.Client{Transport: e.Transport}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return err
	}
	want := h.Status
	if want == 0 {
		want = http.StatusOK
	}
	if response.StatusCode != want {
		return fmt.Errorf("%s answers with HTTP %d instead of %d", h.URL, response.StatusCode, want)
	}
	if h.MCP != nil {
		return h.tools(response.Header.Get("Content-Type"), answer)
	}
	if len(answer) == 0 {
		return fmt.Errorf("%s answers with nothing", h.URL)
	}
	return h.fields(answer)
}

func (h Health) fields(answer []byte) error {
	if len(h.Fields) == 0 {
		return nil
	}
	var document map[string]any
	if err := json.Unmarshal(answer, &document); err != nil {
		return fmt.Errorf("%s answers with no JSON object", h.URL)
	}
	for name, want := range h.Fields {
		got := fmt.Sprint(document[name])
		if document[name] == nil || got == "" || got == "[]" || got == "map[]" || want != "" && got != want {
			return fmt.Errorf("%s answers without the expected %s", h.URL, name)
		}
	}
	return nil
}

func (h Health) tools(contentType string, answer []byte) error {
	if strings.HasPrefix(contentType, "text/event-stream") {
		var data []byte
		for line := range bytes.Lines(answer) {
			if text, found := bytes.CutPrefix(line, []byte("data:")); found {
				data = append(data, bytes.TrimSpace(text)...)
			}
		}
		answer = data
	}
	var message struct {
		ID     int
		Error  json.RawMessage
		Result struct{ Tools []struct{ Name string } }
	}
	if json.Unmarshal(answer, &message) != nil || message.ID != 1 || message.Error != nil || len(message.Result.Tools) == 0 {
		return errors.New("the MCP server lists no tools")
	}
	for _, name := range h.MCP.Tools {
		if !slices.ContainsFunc(message.Result.Tools, func(tool struct{ Name string }) bool { return tool.Name == name }) {
			return fmt.Errorf("the MCP server has no tool %s", name)
		}
	}
	return nil
}

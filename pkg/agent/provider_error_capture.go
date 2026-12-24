package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
)

type providerErrorCaptureKey struct{}

type providerErrorCapture struct {
	mu         sync.Mutex
	StatusCode int
	RawJSON    []byte
	Message    string
}

func (c *providerErrorCapture) reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.StatusCode = 0
	c.RawJSON = nil
	c.Message = ""
	c.mu.Unlock()
}

func (c *providerErrorCapture) reason() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	msg := c.Message
	c.mu.Unlock()
	if msg == "" {
		return ""
	}
	return truncateRunesSafe(redactSecretValues(msg), 500)
}

func (c *providerErrorCapture) raw() []byte {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.RawJSON...)
}

func (c *providerErrorCapture) status() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.StatusCode
}

func extractProviderErrorMessage(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err == nil && payload != nil {
		for _, key := range []string{"message", "detail", "error"} {
			if msg := strings.TrimSpace(findJSONString(payload, key)); msg != "" {
				return msg
			}
		}
	}
	return trimmed
}

type providerErrorTransport struct {
	base http.RoundTripper
}

func newProviderErrorTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &providerErrorTransport{base: base}
}

func (t *providerErrorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	capture, _ := req.Context().Value(providerErrorCaptureKey{}).(*providerErrorCapture)
	if capture != nil {
		capture.reset()
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 400 || capture == nil {
		return resp, nil
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if readErr != nil {
		return resp, nil
	}
	capture.mu.Lock()
	capture.StatusCode = resp.StatusCode
	capture.RawJSON = append([]byte(nil), body...)
	capture.Message = extractProviderErrorMessage(body)
	capture.mu.Unlock()
	return resp, nil
}

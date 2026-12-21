package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// TestOpenAIAdapter_ErrorClassification drives the REAL openai-go 3.71 adapter
// (NewOpenAIModel through adk-utils-go) against an httptest server returning each
// status class the fallback logic classifies on, and asserts BOTH classifiers on
// the error the adapter actually returns - not on a hand-built error. This pins
// the bump (openai-go 3.47 -> 3.71) where Error() stopped carrying the provider
// message, so classification can no longer rely on the formatted text alone.
func TestOpenAIAdapter_ErrorClassification(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		wantQualify bool
		wantReset   bool
	}{
		{
			name:        "429 too many requests (no reset body)",
			status:      http.StatusTooManyRequests,
			body:        `{"error":{"message":"Rate limit exceeded","type":"rate_limit_error"}}`,
			wantQualify: true, wantReset: false,
		},
		{
			name:        "429 with z.ai-style reset-at body",
			status:      http.StatusTooManyRequests,
			body:        `{"error":{"code":"1308","message":"Usage limit reached for 5 hour. Your limit will reset at 2026-09-19 12:14:43"}}`,
			wantQualify: true, wantReset: true,
		},
		{
			name:        "401 unauthorized",
			status:      http.StatusUnauthorized,
			body:        `{"error":{"message":"Incorrect API key provided","type":"invalid_request_error"}}`,
			wantQualify: false, wantReset: false,
		},
		{
			name:        "403 forbidden",
			status:      http.StatusForbidden,
			body:        `{"error":{"message":"You do not have access","type":"permission_error"}}`,
			wantQualify: false, wantReset: false,
		},
		{
			name:        "500 internal server error",
			status:      http.StatusInternalServerError,
			body:        `{"error":{"message":"internal error","type":"server_error"}}`,
			wantQualify: true, wantReset: false,
		},
		{
			name:        "503 service unavailable",
			status:      http.StatusServiceUnavailable,
			body:        `{"error":{"message":"Service is overloaded","type":"server_error"}}`,
			wantQualify: true, wantReset: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			zero := 0
			cfg := &RuntimeConfig{
				Provider:       "openai",
				Endpoint:       srv.URL,
				Model:          "m",
				APIKey:         "k",
				MaxRetries:     &zero,
				TimeoutSeconds: 30,
			}
			adapter := NewOpenAIModel(cfg)

			ctx := context.Background()
			req := &model.LLMRequest{
				Model: cfg.Model,
				Contents: []*genai.Content{{
					Role:  genai.RoleUser,
					Parts: []*genai.Part{{Text: "hello"}},
				}},
			}
			var errFromAdapter error
			for _, respErr := range adapter.GenerateContent(ctx, req, false) {
				if respErr != nil {
					errFromAdapter = respErr
				}
			}
			if errFromAdapter == nil {
				t.Fatalf("expected adapter error for HTTP %d, got nil", tc.status)
			}

			if got := IsQualifyingFallbackError(errFromAdapter); got != tc.wantQualify {
				t.Errorf("IsQualifyingFallbackError(%v) = %v, want %v", errFromAdapter, got, tc.wantQualify)
			}
			resetAt, gotReset := ParseQuotaResetHint(errFromAdapter)
			if gotReset != tc.wantReset {
				t.Errorf("ParseQuotaResetHint(%v) = (resetAt=%v, %v), want reset-hint %v", errFromAdapter, resetAt, gotReset, tc.wantReset)
			}
			if tc.wantReset && !strings.Contains(resetAt.Format(quotaResetTimeLayout), "2026-09-19 12:14:43") {
				t.Errorf("ParseQuotaResetHint resetAt = %v, want 2026-09-19 12:14:43", resetAt)
			}
		})
	}
}

// keep fmt referenced (used by error messages above)
var _ = fmt.Sprintf

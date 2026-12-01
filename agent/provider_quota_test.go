package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestIsQuotaExhaustedMessage(t *testing.T) {
	t.Parallel()
	positive := []string{
		`{"error":{"code":"insufficient_quota"}}`,
		`RESOURCE_EXHAUSTED`,
		`You exceeded your current quota, please check your plan and billing details.`,
		`billing_not_active`,
		`credit balance is too low`,
		`insufficient funds, please top up`,
		// A free tier's period allowance is reported as 429 but does not clear
		// inside a retry ladder, so it belongs with the terminal caps.
		`openai: status 429: {"error":{"type":"FreeUsageLimitError","message":"Free usage limit reached. Free models work in OpenCode"}}`,
		`usage_limit_reached: daily allowance spent`,
	}
	for _, message := range positive {
		if !IsQuotaExhaustedMessage(message) {
			t.Errorf("expected quota classification for %q", message)
		}
	}

	negative := []string{
		`status 429: rate limit exceeded`,
		`RESOURCE_EXHAUSTED: rate limit exceeded`,
		`too many requests per minute`,
		`quota exceeded for quota metric GenerateRequestsPerMinutePerProjectPerBaseModel`,
		`RESOURCE_EXHAUSTED: TPM quota exceeded`,
		`tokens per minute quota exceeded`,
		`rate_limit_exceeded: requests per second`,
		`status 401: invalid api key`,
		`status 401: insufficient_quota`,
		`HTTP 403: billing_hard_limit_reached`,
		`status 500: internal server error`,
		`status=503: insufficient_quota`,
		`context length exceeded`,
	}
	for _, message := range negative {
		if IsQuotaExhaustedMessage(message) {
			t.Errorf("unexpected quota classification for %q", message)
		}
	}
}

// The OpenCode free tier reports an exhausted period allowance as 429
// FreeUsageLimitError. It is still classified as exhaustion — it does not clear
// inside a rate window — but MayBeSpuriousQuotaVerdict marks it as the one class
// that must be replayed before it is trusted (see its doc comment).
func TestIsQuotaWindowMessage(t *testing.T) {
	t.Parallel()
	positive := []string{
		`status 429: rate limit exceeded`,
		`too many requests per minute`,
		`RESOURCE_EXHAUSTED: TPM quota exceeded`,
		`quota exceeded for quota metric GenerateRequestsPerMinutePerProjectPerBaseModel`,
	}
	for _, message := range positive {
		if !IsQuotaWindowMessage(message) {
			t.Errorf("expected usage-window classification for %q", message)
		}
		if IsQuotaExhaustedMessage(message) {
			t.Errorf("usage window must not be classified as permanent exhaustion: %q", message)
		}
	}

	negative := []string{
		`{"error":{"code":"insufficient_quota"}}`,
		`billing_hard_limit_reached`,
		`status 401: invalid api key`,
		`status 500: internal server error`,
		`context length exceeded`,
		`openai: status 429: {"error":{"type":"FreeUsageLimitError","message":"Free usage limit reached. Free models work in OpenCode"}}`,
	}
	for _, message := range negative {
		if IsQuotaWindowMessage(message) {
			t.Errorf("unexpected usage-window classification for %q", message)
		}
	}
	if !IsQuotaExhaustedMessage(negative[len(negative)-1]) {
		t.Error("a free-tier period cap must be classified as exhaustion")
	}
}

// Only the free-tier allowance message is worth replaying before its verdict is
// believed. Everything else that counts as exhaustion is a real balance or
// billing state that no retry can change.
func TestMayBeSpuriousQuotaVerdict(t *testing.T) {
	t.Parallel()
	positive := []string{
		`openai: status 402: {"error":{"message":"[429]: {\"type\":\"error\",\"error\":{\"type\":\"FreeUsageLimitError\",\"message\":\"Free usage limit reached. Free models work in OpenCode\"}}"}}`,
		`openai: status 429: {"error":{"type":"FreeUsageLimitError","message":"Free usage limit reached."}}`,
		`free_tier_limit_exhausted`,
		`free tier quota reached`,
	}
	for _, message := range positive {
		if !MayBeSpuriousQuotaVerdict(message) {
			t.Errorf("expected a confirmation for %q", message)
		}
		if !IsQuotaExhaustedMessage(message) {
			t.Errorf("a replayed verdict must still be classified as exhaustion: %q", message)
		}
	}

	negative := []string{
		`openai: status 402: insufficient_quota`,
		`anthropic: status 402: insufficient credit balance`,
		`billing_hard_limit_reached`,
		`status 429: rate limit exceeded`,
		`status 401: invalid api key`,
		``,
	}
	for _, message := range negative {
		if MayBeSpuriousQuotaVerdict(message) {
			t.Errorf("unexpected confirmation for %q", message)
		}
	}
}

func TestQuotaAwareTransportOnlyNormalizesExplicitQuota429(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		status     int
		body       string
		wantStatus int
	}{
		{name: "quota", status: http.StatusTooManyRequests, body: `{"code":"insufficient_quota"}`, wantStatus: http.StatusPaymentRequired},
		{name: "ordinary rate limit", status: http.StatusTooManyRequests, body: `{"message":"rate limit exceeded"}`, wantStatus: http.StatusTooManyRequests},
		{name: "server error", status: http.StatusInternalServerError, body: `insufficient_quota`, wantStatus: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := quotaAwareTransport{base: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tt.status,
					Status:     http.StatusText(tt.status),
					Body:       io.NopCloser(strings.NewReader(tt.body)),
					Header:     make(http.Header),
				}, nil
			})}
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.invalid", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := transport.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status=%d, want %d", resp.StatusCode, tt.wantStatus)
			}
			gotBody, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotBody) != tt.body {
				t.Fatalf("body=%q, want %q", gotBody, tt.body)
			}
		})
	}
}

func TestProviderDoesNotRetryExplicitQuota429(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}`)
	}))
	defer upstream.Close()

	provider, err := ConfigFrom("openai", "test-model", upstream.URL, "test-key", "").NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	var streamErr error
	for _, err := range provider.Stream(context.Background(), llm.CompletionRequest{
		Messages: []llm.Message{llm.UserText("ping")},
	}) {
		if err != nil {
			streamErr = err
		}
	}
	if streamErr == nil || !IsQuotaExhaustedMessage(streamErr.Error()) {
		t.Fatalf("expected explicit quota error, got %v", streamErr)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("explicit quota request retried %d times, want exactly one request", got)
	}
}

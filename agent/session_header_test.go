package agent

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/transcript"
)

// fakeRT records the request it saw and returns a minimal 200 response.
type fakeRT struct{ seen *http.Request }

func (f *fakeRT) RoundTrip(req *http.Request) (*http.Response, error) {
	f.seen = req
	return &http.Response{
		StatusCode: 200,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("")),
	}, nil
}

func newReq(ctx context.Context) *http.Request {
	req, _ := http.NewRequestWithContext(ctx, "POST", "https://api.example.com/v1/messages", strings.NewReader("{}"))
	return req
}

func TestSessionHeaderInjectedFromContext(t *testing.T) {
	base := &fakeRT{}
	rt := quotaAwareTransport{base: base, sessionHeaderKey: "x-session-id"}
	ctx := transcript.WithSessionID(context.Background(), "conv-42")
	if _, err := rt.RoundTrip(newReq(ctx)); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if got := base.seen.Header.Get("x-session-id"); got != "conv-42" {
		t.Fatalf("x-session-id = %q, want conv-42", got)
	}
}

func TestSessionHeaderSkippedWhenKeyEmpty(t *testing.T) {
	base := &fakeRT{}
	rt := quotaAwareTransport{base: base} // no key configured
	ctx := transcript.WithSessionID(context.Background(), "conv-42")
	if _, err := rt.RoundTrip(newReq(ctx)); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	// The header name is whatever the user would have set; with no key, nothing
	// session-related is added. Assert the common key stays absent.
	if got := base.seen.Header.Get("x-session-id"); got != "" {
		t.Fatalf("unexpected session header %q with empty key", got)
	}
}

func TestSessionHeaderSkippedWhenNoSessionID(t *testing.T) {
	base := &fakeRT{}
	rt := quotaAwareTransport{base: base, sessionHeaderKey: "x-session-id"}
	// Context carries no session id (transcript persistence off).
	if _, err := rt.RoundTrip(newReq(context.Background())); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if got := base.seen.Header.Get("x-session-id"); got != "" {
		t.Fatalf("x-session-id = %q, want empty when no session id on context", got)
	}
}

// zenSessionShape is the id format 9router forwards to opencode zen. Anything
// else is discarded and replaced with a synthetic id, which is the bug this
// mapping exists to avoid.
var zenSessionShape = regexp.MustCompile(`^ses_[0-9a-f]{12}[0-9A-Za-z]{14}$`)

func TestZenSessionIDShapeAndStability(t *testing.T) {
	for _, sid := range []string{"conv-13", "exp2-worker-i1", "conntest-http://127.0.0.1:20128/v1\x00artex-main"} {
		got := zenSessionID(sid)
		if !zenSessionShape.MatchString(got) {
			t.Fatalf("zenSessionID(%q) = %q, does not match %s", sid, got, zenSessionShape)
		}
		if again := zenSessionID(sid); again != got {
			t.Fatalf("zenSessionID(%q) not stable: %q then %q", sid, got, again)
		}
	}
	if zenSessionID("conv-13") == zenSessionID("conv-14") {
		t.Fatal("adjacent sessions collided")
	}
}

func TestSessionHeaderRewritesOnlyZenHeader(t *testing.T) {
	if got := sessionHeaderValue("X-OpenCode-Session", "conv-13"); !zenSessionShape.MatchString(got) {
		t.Fatalf("x-opencode-session value = %q, want a zen-shaped id", got)
	}
	if got := sessionHeaderValue("x-session-id", "conv-13"); got != "conv-13" {
		t.Fatalf("x-session-id value = %q, want the id verbatim", got)
	}
}

func TestZenSessionHeaderInjectedOnWire(t *testing.T) {
	base := &fakeRT{}
	rt := quotaAwareTransport{base: base, sessionHeaderKey: zenSessionHeader}
	ctx := transcript.WithSessionID(context.Background(), "conv-13")
	if _, err := rt.RoundTrip(newReq(ctx)); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	got := base.seen.Header.Get(zenSessionHeader)
	if !zenSessionShape.MatchString(got) {
		t.Fatalf("%s = %q, want a zen-shaped id", zenSessionHeader, got)
	}
	if got != zenSessionID("conv-13") {
		t.Fatalf("%s = %q, want %q", zenSessionHeader, got, zenSessionID("conv-13"))
	}
}

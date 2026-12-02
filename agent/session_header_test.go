package agent

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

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

// withFixedClock pins zenNow and empties the prefix cache for the duration of a
// test, so id minting is deterministic.
func withFixedClock(t *testing.T, at time.Time) {
	t.Helper()
	prev := zenNow
	zenNow = func() time.Time { return at }
	zenPrefixes.Clear()
	zenPrefixSize.Store(0)
	t.Cleanup(func() {
		zenNow = prev
		zenPrefixes.Clear()
		zenPrefixSize.Store(0)
	})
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

func zenPrefixOf(t *testing.T, id string) uint64 {
	t.Helper()
	if !zenSessionShape.MatchString(id) {
		t.Fatalf("%q is not a zen-shaped id", id)
	}
	p, err := strconv.ParseUint(id[len("ses_"):len("ses_")+12], 16, 64)
	if err != nil {
		t.Fatalf("parse prefix of %q: %v", id, err)
	}
	return p
}

func TestZenSessionIDShapeAndStability(t *testing.T) {
	withFixedClock(t, time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC))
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

// The prefix is not an opaque hash: zen decodes it back to a creation instant
// and refuses ids whose instant falls outside its window. Minting from the clock
// is what keeps ARTEX inside that window.
func TestZenSessionIDEncodesCreationInstant(t *testing.T) {
	at := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)
	withFixedClock(t, at)
	p := zenPrefixOf(t, zenSessionID("conv-13"))
	if got := zenPrefixTime(p); !got.Equal(at) {
		t.Fatalf("prefix decodes to %s, want %s", got, at)
	}
	if p&0xfff != zenPrefixMarker {
		t.Fatalf("prefix %012x low bits = %#x, want %#x", p, p&0xfff, zenPrefixMarker)
	}
}

// A conversation must keep the identity it was admitted under. Advancing the
// clock must not re-mint it: a moving prefix presents every turn as a new
// session, which the free tier refuses.
func TestZenSessionIDFrozenAfterFirstUse(t *testing.T) {
	withFixedClock(t, time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC))
	first := zenSessionID("conv-13")
	zenNow = func() time.Time { return time.Date(2026, 12, 3, 3, 0, 0, 0, time.UTC) }
	if again := zenSessionID("conv-13"); again != first {
		t.Fatalf("id moved with the clock: %q then %q", first, again)
	}
}

// Two conversations that start in the same millisecond share a prefix but must
// not share a whole id.
func TestZenSessionIDsDifferAtTheSameInstant(t *testing.T) {
	withFixedClock(t, time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC))
	a, b := zenSessionID("conv-13"), zenSessionID("conv-14")
	if a == b {
		t.Fatalf("distinct sessions share id %q", a)
	}
	if zenPrefixOf(t, a) != zenPrefixOf(t, b) {
		t.Fatal("sessions minted at one instant should share a prefix")
	}
}

func TestZenPrefixDescendsWithTime(t *testing.T) {
	now := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)
	older := zenPrefixAt(now.Add(-time.Hour))
	newer := zenPrefixAt(now)
	if older <= newer {
		t.Fatalf("prefix must descend as time advances: older %012x, newer %012x", older, newer)
	}
	if older>>12-newer>>12 != 3600000 {
		t.Fatalf("prefix lost its millisecond scale: %d", older>>12-newer>>12)
	}
}

func TestSessionHeaderRewritesOnlyZenHeader(t *testing.T) {
	withFixedClock(t, time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC))
	if got := sessionHeaderValue("X-OpenCode-Session", "conv-13"); !zenSessionShape.MatchString(got) {
		t.Fatalf("x-opencode-session value = %q, want a zen-shaped id", got)
	}
	if got := sessionHeaderValue("x-session-id", "conv-13"); got != "conv-13" {
		t.Fatalf("x-session-id value = %q, want the id verbatim", got)
	}
}

func TestZenSessionHeaderInjectedOnWire(t *testing.T) {
	withFixedClock(t, time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC))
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

// refusalRT answers every request with one canned status and body, recording the
// session header each request carried.
type refusalRT struct {
	status int
	body   string
	seen   []string
}

func (f *refusalRT) RoundTrip(req *http.Request) (*http.Response, error) {
	f.seen = append(f.seen, req.Header.Get(zenSessionHeader))
	return &http.Response{
		StatusCode: f.status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(f.body)),
	}, nil
}

// A refused session must not be replayed on the same id: the free tier's
// allowance is per session, so the confirmation replay has to present a fresh
// one or it repeats the refusal until the daily reset.
func TestZenSessionHeaderRotatesAfterRefusal(t *testing.T) {
	at := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)
	withFixedClock(t, at)
	base := &refusalRT{status: 429, body: `{"error":{"type":"FreeUsageLimitError","message":"Free usage limit reached"}}`}
	rt := quotaAwareTransport{base: base, sessionHeaderKey: zenSessionHeader}
	ctx := transcript.WithSessionID(context.Background(), "conv-13")

	if _, err := rt.RoundTrip(newReq(ctx)); err != nil {
		t.Fatalf("first RoundTrip: %v", err)
	}
	// The replay happens later in wall-clock time; a re-mint at the same instant
	// would legitimately reproduce the same prefix.
	zenNow = func() time.Time { return at.Add(2 * time.Second) }
	if _, err := rt.RoundTrip(newReq(ctx)); err != nil {
		t.Fatalf("second RoundTrip: %v", err)
	}
	if len(base.seen) != 2 || base.seen[0] == base.seen[1] {
		t.Fatalf("session id did not rotate after refusal: %v", base.seen)
	}
	if !zenSessionShape.MatchString(base.seen[1]) {
		t.Fatalf("rotated id %q is not zen-shaped", base.seen[1])
	}
	// A success afterwards keeps the rotated id.
	base.status = 200
	base.body = ""
	if _, err := rt.RoundTrip(newReq(ctx)); err != nil {
		t.Fatalf("third RoundTrip: %v", err)
	}
	if base.seen[2] != base.seen[1] {
		t.Fatalf("id moved after a success: %q then %q", base.seen[1], base.seen[2])
	}
}

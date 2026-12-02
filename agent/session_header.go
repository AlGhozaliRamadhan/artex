package agent

import (
	"crypto/sha256"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// zenSessionHeader is the header opencode zen reads to identify a conversation.
// 9router (which fronts zen here) forwards the client's value only when it
// matches zen's id shape; otherwise it mints its own.
const zenSessionHeader = "x-opencode-session"

// zenSessionAlphabet is the 62-character set zen uses after the 12 hex digits.
const zenSessionAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// zenEpochMS anchors the descending timestamp zen encodes in the 12-hex prefix
// of a session id. Ids captured from the CLI satisfy
//
//	prefix = ((zenEpochMS - createdAtMS) << 12) | 0xffe
//
// to within the clock skew of the capture (the samples put the anchor 5s from
// 27<<36), and the range zen admits spans days, so the constant only has to
// keep the decoded instant near the truth. The low 12 bits are 0xffe in every
// real id and 0xfff is refused, so the marker is not decorative: it is the part
// of the prefix zen validates literally.
const zenEpochMS = int64(27) << 36 // 1_855_425_871_872

// zenPrefixMarker is the low-12-bit value every admitted prefix carries.
const zenPrefixMarker = 0xffe

// zenPrefixMaxEntries bounds the session -> prefix cache. Exceeding it drops the
// whole map: the only cost is that conversations already in flight are minted a
// new (equally valid) prefix on their next request.
const zenPrefixMaxEntries = 8192

// zenNow is the clock, indirected so tests can mint from a fixed instant.
var zenNow = time.Now

var (
	zenPrefixes   sync.Map // ARTEX session id -> uint64 prefix
	zenPrefixSize atomic.Int64
)

// sessionHeaderValue renders the value for a configured session header. ARTEX
// session ids are descriptive (conv-13, exp2-worker-i1) and do not look like a
// zen session, so a gateway fronting zen silently replaces them: 9router only
// forwards an id matching ^ses_[0-9a-f]{12}[0-9A-Za-z]{14}$, and otherwise
// derives one from the request. That derivation is unstable for ARTEX's request
// shapes (it keys on the first assistant text, and falls back to a random id when
// there is none or it is short), so each call arrives as a brand-new session. The
// free tier admits a session once and then keeps it alive; a stream of new ones is
// refused. Deriving a stable zen-shaped id from ARTEX's own session id keeps one
// conversation on one identity for as long as that identity is admitted; when the
// gateway refuses it, zenForgetSession drops it and the next request mints a new
// one, which is what turns a spent session back into a working turn.
//
// Only the zen header is rewritten. Any other configured header carries the
// session id verbatim, which is what its gateway expects.
func sessionHeaderValue(key, sessionID string) string {
	if strings.EqualFold(strings.TrimSpace(key), zenSessionHeader) {
		return zenSessionID(sessionID)
	}
	return sessionID
}

// zenSessionID maps an arbitrary ARTEX session id onto zen's
// ses_<12 hex><14 base62> shape. The prefix is the session's creation instant
// (minted on first use and then frozen until the gateway refuses it, so the
// turns of one conversation share an identity while it is admitted); the suffix
// is derived from the ARTEX id so different conversations never share a whole id
// even when they start in the same millisecond.
func zenSessionID(sessionID string) string {
	sum := sha256.Sum256([]byte("artex-zen\x00" + sessionID))
	var b strings.Builder
	b.Grow(len("ses_") + 12 + 14)
	b.WriteString("ses_")
	b.WriteString(fmt.Sprintf("%012x", zenSessionPrefix(sessionID)))
	for _, v := range sum[6:20] { // 14 base62 characters
		b.WriteByte(zenSessionAlphabet[int(v)%len(zenSessionAlphabet)])
	}
	return b.String()
}

// zenSessionPrefix returns the 12-hex prefix for a conversation, minting it from
// the current clock the first time the conversation is seen. Stability matters
// more than freshness: zen keys admission to the identity, so a prefix that
// moved between turns would present each request as a new session.
func zenSessionPrefix(sessionID string) uint64 {
	if v, ok := zenPrefixes.Load(sessionID); ok {
		return v.(uint64)
	}
	if zenPrefixSize.Load() >= zenPrefixMaxEntries {
		zenPrefixes.Clear()
		zenPrefixSize.Store(0)
	}
	p := zenPrefixAt(zenNow())
	actual, loaded := zenPrefixes.LoadOrStore(sessionID, p)
	if !loaded {
		zenPrefixSize.Add(1)
		// One line per conversation: the minted id is the credential the free
		// tier admits, so its exact value and mint time are what a refusal has
		// to be diagnosed against.
		slog.Info("[llm] minted zen session prefix", "session", sessionID,
			"prefix", fmt.Sprintf("%012x", actual.(uint64)),
			"decoded", zenPrefixTime(actual.(uint64)).Format(time.RFC3339))
	}
	return actual.(uint64)
}

// zenForgetSession drops a conversation's minted prefix so its next request is
// a new session. The free tier's allowance is per session and a large turn can
// exhaust it; replaying on the spent id is refused until the daily reset, while
// a freshly minted id is admitted at once. Called only after the gateway has
// already refused this id, so the worst case is a cache miss on a request that
// was going to fail anyway.
func zenForgetSession(sessionID string) {
	if _, ok := zenPrefixes.LoadAndDelete(sessionID); ok {
		zenPrefixSize.Add(-1)
		slog.Info("[llm] rotated zen session after a free-tier refusal", "session", sessionID)
	}
}

// zenPrefixAt renders the prefix that encodes t. The subtraction is what makes
// the value descend as time advances; the 48-bit guard keeps the result inside
// the 12 hex digits zen's regex allows, falling back to the marker alone if the
// host clock is more than 2^36 ms (about 795 days) behind the anchor — a clock
// that wrong is broken anyway, and the alternative is emitting an id zen cannot
// parse.
func zenPrefixAt(t time.Time) uint64 {
	ms := t.UnixMilli()
	if ms >= zenEpochMS {
		return zenPrefixMarker
	}
	d := uint64(zenEpochMS - ms)
	if d > (0xffffffffffff >> 12) {
		return zenPrefixMarker
	}
	return (d << 12) | zenPrefixMarker
}

// zenPrefixTime decodes a prefix back to the instant it encodes. Used by tests
// and diagnostics; the production path only writes prefixes.
func zenPrefixTime(prefix uint64) time.Time {
	return time.UnixMilli(zenEpochMS - int64(prefix>>12)).UTC()
}

package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// zenSessionHeader is the header opencode zen reads to identify a conversation.
// 9router (which fronts zen here) forwards the client's value only when it
// matches zen's id shape; otherwise it mints its own.
const zenSessionHeader = "x-opencode-session"

// zenSessionAlphabet is the 62-character set zen uses after the 12 hex digits.
const zenSessionAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// sessionHeaderValue renders the value for a configured session header. ARTEX
// session ids are descriptive (conv-13, exp2-worker-i1) and do not look like a
// zen session, so a gateway fronting zen silently replaces them: 9router only
// forwards an id matching ^ses_[0-9a-f]{12}[0-9A-Za-z]{14}$, and otherwise
// derives one from the request. That derivation is unstable for ARTEX's request
// shapes (it keys on the first assistant text, and falls back to a random id when
// there is none or it is short), so each call arrives as a brand-new session. The
// free tier admits a session once and then keeps it alive; a stream of new ones is
// refused. Deriving a stable zen-shaped id from ARTEX's own session id keeps one
// conversation on one identity for its whole life.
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
// ses_<12 hex><14 base62> shape, deterministically: the same session id always
// yields the same value, and different ids practically never collide.
func zenSessionID(sessionID string) string {
	sum := sha256.Sum256([]byte("artex-zen\x00" + sessionID))
	var b strings.Builder
	b.Grow(len("ses_") + 12 + 14)
	b.WriteString("ses_")
	b.WriteString(hex.EncodeToString(sum[:6])) // 12 lowercase hex digits
	for _, v := range sum[6:20] {              // 14 base62 characters
		b.WriteByte(zenSessionAlphabet[int(v)%len(zenSessionAlphabet)])
	}
	return b.String()
}

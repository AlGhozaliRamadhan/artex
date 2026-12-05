package agent

import (
	"os"
	"strconv"
	"strings"
)

// Per-tool-result head budget (agentcore.Options.MaxToolOutputChars).
//
// Norma's default is 30,000 characters. At ~4 characters per token that is a
// ~7.5K-token tool result, and the transcript re-sends every result on every
// later turn, so one scanner dump can cost tens of thousands of tokens over a
// run. The overflow is not lost: with ToolOutputDir set, norma writes the full
// output to a spill file and the result keeps the pointer, so the model can
// read the rest only when it actually needs it.
//
//	ARTEX_TOOL_OUTPUT_CHARS=8000  default head budget
//	ARTEX_TOOL_OUTPUT_CHARS=0     restore Norma's 30,000-character default

const (
	toolOutputCharsEnv    = "ARTEX_TOOL_OUTPUT_CHARS"
	defaultToolOutputHead = 8000
)

// ToolOutputChars reports the effective per-result head budget. Exported for the
// startup configuration snapshot; 0 means norma's 30,000-character default is in
// effect.
func ToolOutputChars() int { return toolOutputChars() }

func toolOutputChars() int {
	v := strings.TrimSpace(os.Getenv(toolOutputCharsEnv))
	if v == "" {
		return defaultToolOutputHead
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return defaultToolOutputHead
	}
	// 0 is the explicit opt-out: leave the option unset so norma applies its own
	// 30,000-character default.
	return n
}

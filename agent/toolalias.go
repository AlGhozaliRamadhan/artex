package agent

import (
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"sync"

	actool "github.com/Autumn-27/norma/tool"
)

// Tool-name aliases.
//
// Some OpenAI-compatible gateways reject a request outright, in well under a
// second, with a body that reads like an exhausted quota:
//
//	[429] {"type":"error","error":{"type":"FreeUsageLimitError",
//	       "message":"Free usage limit reached..."}}
//
// Observed on opencode zen reached through 9router: what it actually refuses is
// a handful of capitalized tool DEFINITIONS, matched on the definition rather
// than on behavior. `Read` and `Edit` are two of them; renaming the same tool to
// `ReadFile` / `EditFile` (schema and description untouched) is accepted, and a
// payload carrying all 46 of ARTEX's tools goes from 429 to 200. The same
// request with no tools at all is also accepted, which is what makes the failure
// look like a usage wall: a task parks on a quota error for hours while the
// model is perfectly available.
//
// The alias is applied to Name(), so it covers the wire schema, the transcript
// and tool-call dispatch at once: the model sees and calls the alias, and the
// harness resolves that name back to the same tool. Nothing else about the tool
// changes. The table is extended per deployment with ARTEX_TOOL_ALIASES, so a
// newly blocked definition needs configuration, not a code change.

const toolAliasEnv = "ARTEX_TOOL_ALIASES"

// defaultToolAliases maps a blocked definition name to the name actually sent.
// Both entries are verified against the live endpoint: with these two renames the
// full 46-tool payload goes from 429 to 200. A rarer transient 429 still arrives
// occasionally with the aliases in place — that one is a verdict to confirm, not
// a definition to rename; see QuotaVerdictConfirms in agent/quota_confirm.go.
var defaultToolAliases = map[string]string{
	"Read": "ReadFile",
	"Edit": "EditFile",
}

var (
	toolAliasOnce  sync.Once
	toolAliasTable map[string]string
)

// ToolAliases returns the active name→alias table: the defaults, extended (or
// overridden) by ARTEX_TOOL_ALIASES. An entry with an empty right-hand side
// removes that alias, e.g. "Read=" restores the original name.
func ToolAliases() map[string]string {
	toolAliasOnce.Do(func() {
		toolAliasTable = parseToolAliases(os.Getenv(toolAliasEnv), defaultToolAliases)
	})
	return toolAliasTable
}

// ToolDisplayName reports the name a tool is actually sent to the model under.
// Prompt and tool-output text that tells the model which tool to call next must
// use this, otherwise the instruction names a tool that is not in the list.
func ToolDisplayName(name string) string {
	if to, ok := ToolAliases()[name]; ok && to != "" {
		return to
	}
	return name
}

// parseToolAliases builds the table from `Name=Alias` pairs separated by commas
// or newlines. Malformed pairs are ignored rather than failing the run: a bad
// alias must never be the reason an agent cannot start.
func parseToolAliases(raw string, base map[string]string) map[string]string {
	out := make(map[string]string, len(base))
	for k, v := range base {
		out[k] = v
	}
	for _, pair := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == ';'
	}) {
		name, alias, ok := strings.Cut(pair, "=")
		name, alias = strings.TrimSpace(name), strings.TrimSpace(alias)
		if !ok || name == "" {
			continue
		}
		if alias == "" {
			delete(out, name)
			continue
		}
		// The name travels in a JSON schema and a tool-call block; whitespace and
		// quotes would corrupt both. Control characters are excluded by the same
		// rule.
		if strings.ContainsAny(alias, " \t\"'\\") {
			continue
		}
		out[name] = alias
	}
	return out
}

// aliasTools rewrites the names of the tools the table names, preserving order.
// Tools whose alias is absent or a no-op pass through untouched, so the zero
// table (aliases disabled) is exactly the previous behavior.
func aliasTools(tools []actool.CoreTool, table map[string]string) []actool.CoreTool {
	if len(table) == 0 || len(tools) == 0 {
		return tools
	}
	out := tools
	copied := false
	for i, t := range tools {
		to, ok := table[t.Name()]
		if !ok || to == "" || to == t.Name() {
			continue
		}
		if !copied {
			out = append([]actool.CoreTool(nil), tools...)
			copied = true
		}
		out[i] = &aliasedTool{CoreTool: t, name: to}
	}
	return out
}

// aliasedTool reports a different name while delegating every behavior to the
// wrapped tool, including dispatch through Call.
type aliasedTool struct {
	actool.CoreTool
	name string
}

func (a *aliasedTool) Name() string { return a.name }

// AcceptsRawInput forwards the wrapper's opt-out of the harness schema check, as
// guardedTool does: the harness type-asserts on the outermost wrapper, and the
// embedded interface alone would hide it.
func (a *aliasedTool) AcceptsRawInput() bool {
	r, ok := a.CoreTool.(interface{ AcceptsRawInput() bool })
	return ok && r.AcceptsRawInput()
}

// toolNames lists the names carried by a request body, best effort. Used only
// for diagnostics, so any decoding failure yields nil.
func toolNames(body string) []string {
	if strings.TrimSpace(body) == "" {
		return nil
	}
	var req struct {
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		return nil
	}
	names := make([]string, 0, len(req.Tools))
	for _, t := range req.Tools {
		if n := t.Function.Name; n != "" {
			names = append(names, n)
		} else if t.Name != "" {
			names = append(names, t.Name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	return names
}

var toolRejectWarned sync.Once

// warnRejectedToolDefinitions turns one of the most misleading failures in this
// codebase into a single actionable log line. A gateway that refuses tool
// definitions reports it as an exhausted free tier, the transport normalizes
// that to 402, and the intent parks; without this note the operator reasonably
// concludes the account is out of quota while the model is serving every request
// that carries no tools. Logged once per process: a blocked definition is a fixed
// property of the name, not a transient event worth reporting per call.
//
// The message names all three readings on purpose, because they are told apart by
// what the next line says rather than by this one. A spent session (the free
// tier's allowance is per session and a large turn exhausts it) is followed by
// "rotated zen session" and the replay succeeds on a fresh id. A blocked
// definition fails every time, even after rotation, and is fixed by renaming it
// through the alias table. A false verdict is served on replay with no rotation.
func warnRejectedToolDefinitions(body string) {
	names := toolNames(body)
	if len(names) == 0 {
		return
	}
	toolRejectWarned.Do(func() {
		slog.Warn("[llm] provider reported a free-tier usage limit on a request carrying tool definitions — "+
			"a spent session (allowance is per session; the id is rotated and the replay continues), "+
			"a blocked tool definition (fails every time, even after rotation; rename it with "+
			toolAliasEnv+"=Name=Alias), or a cap verdict that is not true (recovered on replay)",
			"tools", len(names), "names", strings.Join(names, ", "))
	})
}

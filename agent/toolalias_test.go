package agent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

func TestParseToolAliasesMergesAndValidates(t *testing.T) {
	base := map[string]string{"Read": "ReadFile", "Edit": "EditFile"}
	cases := []struct {
		name string
		raw  string
		want map[string]string
	}{
		{"empty keeps defaults", "", base},
		{"adds a pair", "View=ViewFile", map[string]string{"Read": "ReadFile", "Edit": "EditFile", "View": "ViewFile"}},
		{"overrides", "Read=OpenFile", map[string]string{"Read": "OpenFile", "Edit": "EditFile"}},
		{"empty value removes", "Edit=", map[string]string{"Read": "ReadFile"}},
		{"several with separators", "View=ViewFile; StrReplace=Replace,READ=ReadFile", map[string]string{"Read": "ReadFile", "Edit": "EditFile", "View": "ViewFile", "StrReplace": "Replace", "READ": "ReadFile"}},
		{"alias with space rejected", "View=View File", base},
		{"alias with quote rejected", `View=View"File`, base},
		{"missing equals ignored", "View", base},
		{"empty name ignored", "=ViewFile", base},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseToolAliases(tc.raw, base)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Fatalf("%s: got %q, want %q (table %v)", k, got[k], v, got)
				}
			}
		})
	}
}

func TestParseToolAliasesDoesNotMutateBase(t *testing.T) {
	base := map[string]string{"Read": "ReadFile"}
	_ = parseToolAliases("Read=Open,View=ViewFile", base)
	if base["Read"] != "ReadFile" || len(base) != 1 {
		t.Fatalf("base mutated: %v", base)
	}
}

func TestAliasToolsRewritesNameAndKeepsBehavior(t *testing.T) {
	called := 0
	read := actool.Build(actool.Spec{
		Name:        "Read",
		Description: "Reads a file.",
		Schema:      map[string]any{"type": "object", "properties": map[string]any{"file_path": map[string]any{"type": "string"}}},
		Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
			called++
			return actool.Text("contents"), nil
		},
	})
	bash := ragTool("Bash", "Run a command")

	out := aliasTools([]actool.CoreTool{read, bash}, map[string]string{"Read": "ReadFile"})
	if len(out) != 2 {
		t.Fatalf("got %d tools, want 2", len(out))
	}
	if got := out[0].Name(); got != "ReadFile" {
		t.Fatalf("aliased name = %q, want ReadFile", got)
	}
	if got := out[1].Name(); got != "Bash" {
		t.Fatalf("untouched name = %q, want Bash", got)
	}
	// Everything except the name is preserved.
	if out[0].Description() != "Reads a file." {
		t.Fatalf("description changed: %q", out[0].Description())
	}
	if props, _ := out[0].InputSchema()["properties"].(map[string]any); len(props) != 1 {
		t.Fatalf("schema changed: %v", out[0].InputSchema())
	}
	// Dispatch still reaches the original tool.
	res, err := out[0].Call(context.Background(), []byte(`{"file_path":"a"}`), nil)
	if err != nil || res.IsError || called != 1 {
		t.Fatalf("call through alias: err=%v res=%v called=%d", err, res.Flatten(), called)
	}
}

func TestAliasToolsNoOpTable(t *testing.T) {
	tools := []actool.CoreTool{ragTool("Read", "d")}
	for _, table := range []map[string]string{nil, {}, {"Read": ""}, {"Read": "Read"}} {
		out := aliasTools(tools, table)
		if len(out) != 1 || out[0].Name() != "Read" {
			t.Fatalf("table %v: got %v", table, out)
		}
		if &out[0] != &tools[0] {
			t.Fatalf("table %v: rebuilt the slice for a no-op", table)
		}
	}
}

// rawTool opts out of the harness schema check; the alias wrapper must keep that
// opt-out visible through the outer guarded wrapper.
func TestAliasToolsForwardsAcceptsRawInput(t *testing.T) {
	raw := actool.Build(actool.Spec{Name: "record_fact", Description: "d", RawInput: true})
	wrapped := aliasTools([]actool.CoreTool{raw}, map[string]string{"record_fact": "recordFact"})
	if got := wrapped[0].Name(); got != "recordFact" {
		t.Fatalf("name = %q", got)
	}
	if r, ok := wrapped[0].(interface{ AcceptsRawInput() bool }); !ok || !r.AcceptsRawInput() {
		t.Fatalf("AcceptsRawInput not forwarded: %#v", wrapped[0])
	}
	// The outer wrapper the harness actually holds must forward it too.
	if r, ok := guardPanic(wrapped[0]).(interface{ AcceptsRawInput() bool }); !ok || !r.AcceptsRawInput() {
		t.Fatalf("guarded tool hides AcceptsRawInput")
	}
}

func TestAugmentToolsAppliesAliases(t *testing.T) {
	t.Setenv(toolAliasEnv, "")
	base := []actool.CoreTool{ragTool("Read", "Reads a file"), ragTool("Bash", "Run a command")}
	out, _, cleanup := AugmentTools(context.Background(), "worker", base)
	defer cleanup()
	if got := ragNames(out); !slices.Equal(got, []string{"ReadFile", "Bash"}) {
		t.Fatalf("names = %v, want [ReadFile Bash]", got)
	}
}

func TestToolNamesParsesBothShapes(t *testing.T) {
	body := `{"tools":[{"type":"function","function":{"name":"ReadFile"}},{"name":"flat_tool"}]}`
	got := toolNames(body)
	if !slices.Equal(got, []string{"ReadFile", "flat_tool"}) {
		t.Fatalf("got %v", got)
	}
	if toolNames("") != nil || toolNames("not json") != nil || toolNames(`{"messages":[]}`) != nil {
		t.Fatalf("want nil for bodies without tools")
	}
}

func TestWarnRejectedToolDefinitionsQuietWithoutTools(t *testing.T) {
	// Must not panic or log for a body with no tools; the guard exists so a
	// genuine quota wall is not misreported as a tool-definition rejection.
	warnRejectedToolDefinitions(`{"messages":[{"role":"user","content":"hi"}]}`)
	warnRejectedToolDefinitions("")
}

func TestToolDisplayNameFallsBackToOriginal(t *testing.T) {
	if got := ToolDisplayName("Grep"); got != "Grep" {
		t.Fatalf("Grep = %q", got)
	}
	if got := ToolDisplayName("Read"); got == "Read" {
		t.Fatalf("Read should be aliased, got %q", got)
	}
	if !strings.HasPrefix(ToolDisplayName("Read"), "Read") {
		t.Fatalf("alias should stay recognisable: %q", ToolDisplayName("Read"))
	}
}

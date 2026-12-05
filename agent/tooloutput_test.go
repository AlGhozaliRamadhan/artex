package agent

import (
	"os"
	"strings"
	"testing"
)

func TestToolOutputChars(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want int
	}{
		{"", defaultToolOutputHead},
		{"4096", 4096},
		{"0", 0}, // explicit opt-out: norma's 30000 default
		{"-1", defaultToolOutputHead},
		{"not-a-number", defaultToolOutputHead},
	} {
		t.Setenv(toolOutputCharsEnv, tc.env)
		if got := toolOutputChars(); got != tc.want {
			t.Errorf("%s=%q: got %d, want %d", toolOutputCharsEnv, tc.env, got, tc.want)
		}
	}
}

func TestToolOutputCharsUnsetUsesDefault(t *testing.T) {
	t.Setenv(toolOutputCharsEnv, "0") // register restoration
	os.Unsetenv(toolOutputCharsEnv)
	if got := toolOutputChars(); got != defaultToolOutputHead {
		t.Fatalf("unset: got %d, want %d", got, defaultToolOutputHead)
	}
}

// Structural, like the untrusted-boundary check: the four Options literals live
// in run methods that need a database and a provider, so this only asserts each
// lane passes the helper once. A lane that forgets it re-sends norma's 30,000
// characters on every later turn.
func TestToolOutputCharsWiredInOptionsLiterals(t *testing.T) {
	const want = "MaxToolOutputChars:"
	for _, f := range []string{"worker.go", "planner.go", "chat.go", "mainagent.go"} {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, line := range strings.Split(string(src), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), want) {
				n++
				if !strings.Contains(line, "toolOutputChars()") {
					t.Errorf("%s: the option is set but not from toolOutputChars(): %q", f, strings.TrimSpace(line))
				}
			}
		}
		if n != 1 {
			t.Errorf("%s: %d lines starting with %q, want 1", f, n, want)
		}
	}
}

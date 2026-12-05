package tools

import (
	"errors"
	"strings"
	"testing"

	"github.com/Lakeshore-Labs/gbash/commands"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestSearchTools(t *testing.T) {
	merged := map[string]Tool{
		"tools/zeta":      {Tool: &mcp.Tool{Name: "echo", Description: "Returns a literal [x]"}},
		"tools/docs:echo": {Tool: &mcp.Tool{Name: "echo"}},
		"tools/-other":    {Tool: &mcp.Tool{Name: "other"}},
		"tools/unicode":   {Tool: &mcp.Tool{Name: "lookup", Description: "ΟΣ and i\u0307stanbul"}},
	}
	for _, tc := range []struct {
		name       string
		args       []string
		stdout     string
		diagnostic string
	}{
		{name: "advertised names in sorted path order", args: []string{"EcHo"}, stdout: "tools/docs:echo\ntools/zeta\n"},
		{name: "literal substring in description", args: []string{"--tools", "[X]"}, stdout: "tools/zeta\n"},
		{name: "final sigma in description", args: []string{"ος"}, stdout: "tools/unicode\n"},
		{name: "dotted I in query", args: []string{"İstanbul"}, stdout: "tools/unicode\n"},
		{name: "merged filename", args: []string{"docs:"}, stdout: "tools/docs:echo\n"},
		{name: "scope excludes tools", args: []string{"--resources", "--skills", "echo"}},
		{name: "combined scopes include tools", args: []string{"--resources", "echo", "--tools"}, stdout: "tools/docs:echo\ntools/zeta\n"},
		{name: "end of options", args: []string{"--", "-other"}, stdout: "tools/-other\n"},
		{name: "no match", args: []string{"missing"}},
		{name: "missing query", diagnostic: "Usage: search"},
		{name: "empty query", args: []string{""}, diagnostic: "Usage: search"},
		{name: "extra query", args: []string{"foo", "bar"}, diagnostic: "Usage: search"},
		{name: "unknown option", args: []string{"--bad"}, diagnostic: "unknown search option --bad"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			inv := &commands.Invocation{Args: tc.args, Stdout: &stdout, Stderr: &stderr}
			err := searchTools(inv, merged)
			if tc.diagnostic == "" {
				if err != nil || stderr.Len() != 0 {
					t.Fatalf("search: err=%v, stderr=%q", err, stderr.String())
				}
			} else {
				var exit *commands.ExitError
				if !errors.As(err, &exit) || exit.Code != 1 || !strings.Contains(stderr.String(), tc.diagnostic) {
					t.Fatalf("want status 1 and %q, got err=%v, stderr=%q", tc.diagnostic, err, stderr.String())
				}
			}
			if got := stdout.String(); got != tc.stdout {
				t.Fatalf("want stdout %q, got %q", tc.stdout, got)
			}
		})
	}
}

func TestSearchToolsHelp(t *testing.T) {
	for _, flag := range []string{"-h", "--help"} {
		t.Run(flag, func(t *testing.T) {
			var stdout strings.Builder
			if err := searchTools(&commands.Invocation{Args: []string{flag}, Stdout: &stdout}, nil); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(stdout.String(), "Usage: search [--tools] [--resources] [--skills] [--] QUERY") {
				t.Fatalf("missing search usage: %q", stdout.String())
			}
		})
	}
}

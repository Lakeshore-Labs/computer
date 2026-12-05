package tools

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPFSArguments(t *testing.T) {
	tool := Tool{Tool: &mcp.Tool{Name: "search", InputSchema: map[string]any{
		"type":  "object",
		"$defs": map[string]any{"toggle": map[string]any{"type": "boolean"}},
		"properties": map[string]any{
			"count":  map[string]any{"type": "integer"},
			"query":  map[string]any{"type": "string"},
			"switch": map[string]any{"$ref": "#/$defs/toggle"},
			"help":   map[string]any{"type": "boolean"},
			"mixed":  map[string]any{"type": []string{"boolean", "string"}},
		},
		"required":             []string{"query"},
		"additionalProperties": false,
	}}}
	for _, tc := range []struct {
		name         string
		args         []string
		pipe         string
		want         string
		pretty, help bool
		bad          string
	}{
		{name: "flags", args: []string{"--query=001", "--switch", "--pretty", "--count", "-2", "--mixed", "--", "--help=false"}, want: `{"count":-2,"help":false,"mixed":true,"query":"001","switch":true}`, pretty: true},
		{name: "positional", args: []string{`{"query":"x"}`, "--pretty", "false"}, want: `{"query":"x"}`},
		{name: "implicit stdin", pipe: ` {"query":"x"} `, want: ` {"query":"x"} `},
		{name: "explicit stdin", args: []string{"--pretty=true", "-"}, pipe: `{}`, want: `{}`, pretty: true},
		{name: "help", args: []string{"--query=x", "--help", "--unexpected"}, help: true},
		{name: "duplicate", args: []string{"--query=x", "--query=y"}, bad: "duplicate option --query"},
		{name: "unknown", args: []string{"--bogus=x"}, bad: "unknown option --bogus"},
		{name: "missing value", args: []string{"--query", "--count=1"}, bad: "--query needs a value"},
		{name: "mixed input", args: []string{"{}", "--query=x"}, bad: "Pass one JSON object"},
		{name: "not an object", args: []string{"null"}, bad: "expected a JSON object"},
		{name: "invalid integer", args: []string{"--count=1.5"}, bad: "expects a JSON value of type integer"},
		{name: "empty stdin", bad: "expected a JSON object on stdin"},
		{name: "stdin limit", pipe: strings.Repeat(" ", 8*1024*1024+1), bad: "exceed 8 MiB"},
		{name: "named limit", args: []string{"--query=" + strings.Repeat("x", 8*1024*1024)}, bad: "exceed 8 MiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, pretty, help, err := parseToolArgs(tool, tc.args, strings.NewReader(tc.pipe))
			if tc.bad != "" {
				if err == nil || !strings.Contains(err.Error(), tc.bad) {
					t.Fatalf("error = %v, want %q", err, tc.bad)
				}
				return
			}
			if err != nil || string(got) != tc.want || pretty != tc.pretty || help != tc.help {
				t.Fatalf("got (%s, %t, %t, %v), want (%s, %t, %t, nil)", got, pretty, help, err, tc.want, tc.pretty, tc.help)
			}
		})
	}
	manual := toolHelp(tool)
	for _, want := range []string{"search --help", "--query (required)  string", "-- --help (optional)  boolean", "--switch (optional)  boolean", "OUTPUT SCHEMA"} {
		if !strings.Contains(manual, want) {
			t.Errorf("help missing %q:\n%s", want, manual)
		}
	}
}

func TestMCPFSArgumentsExitStatus(t *testing.T) {
	tool := Tool{Tool: &mcp.Tool{Name: "list", InputSchema: map[string]any{"type": "object"}}}
	for _, tc := range []struct {
		args  []string
		usage bool
	}{
		{args: []string{"--name"}, usage: true},
		{args: []string{"null"}, usage: false},
	} {
		_, _, _, err := parseToolArgs(tool, tc.args, nil)
		var usageErr mcpfsUsageError
		if err == nil || errors.As(err, &usageErr) != tc.usage {
			t.Errorf("parse %q = %v, want usage error %t", tc.args, err, tc.usage)
		}
	}
}

func TestMCPFSArgumentsHelpEscapesControls(t *testing.T) {
	tool := Tool{Tool: &mcp.Tool{Name: "list", Description: "description\x1b[2J\nnext line", InputSchema: map[string]any{"type": "object"}}}
	manual := toolHelp(tool)
	if !strings.Contains(manual, `description\u001b[2J`) || !strings.Contains(manual, "\n  next line") {
		t.Fatalf("unexpected help:\n%s", manual)
	}
}

func TestMCPFSArgumentsEmptyObject(t *testing.T) {
	tool := Tool{Tool: &mcp.Tool{Name: "list", InputSchema: map[string]any{"type": "object"}}}
	got, _, _, err := parseToolArgs(tool, nil, nil)
	if err != nil || string(got) != "{}" {
		t.Fatalf("no input = %s, %v", got, err)
	}
	if _, _, _, err := parseToolArgs(tool, []string{"-"}, nil); err == nil {
		t.Fatal("explicit stdin without an object succeeded")
	}
}

func TestMCPFSArgumentsHelpForConditionalInput(t *testing.T) {
	tl := Tool{Tool: &mcp.Tool{Name: "find", InputSchema: json.RawMessage(`{"type":"object","oneOf":[{"required":["id"]},{"required":["name"]}]}`)}}
	manual := toolHelp(tl)
	if !strings.Contains(manual, `"required":["id"]`) || !strings.Contains(manual, `"required":["name"]`) {
		t.Fatalf("help omits the alternatives for JSON input:\n%s", manual)
	}
}

func TestMCPFSLargeSchemaDescription(t *testing.T) {
	description := strings.Repeat("x", 70*1024)
	for _, tc := range []struct {
		name   string
		schema map[string]any
		args   []string
		want   string
	}{
		{"flag", map[string]any{"type": "object", "properties": map[string]any{"enabled": map[string]any{"type": "boolean", "description": description}}}, []string{"--enabled"}, `{"enabled":true}`},
		{"empty", map[string]any{"type": "object", "description": description}, nil, `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := Tool{Tool: &mcp.Tool{Name: "check", InputSchema: tc.schema}}
			if help := toolHelp(tool); !strings.Contains(help, "Detailed help omitted") {
				t.Fatal("oversized schema produced detailed help")
			}
			got, _, _, err := parseToolArgs(tool, tc.args, nil)
			if err != nil || string(got) != tc.want {
				t.Fatalf("arguments = %s, %v; want %s", got, err, tc.want)
			}
		})
	}
}

func TestMCPFSHelpShowsInputConstraints(t *testing.T) {
	tool := Tool{Tool: &mcp.Tool{Name: "choose", InputSchema: json.RawMessage(`{"type":"object","properties":{"size":{"type":"string","enum":["small","large"],"default":"small"},"filter":{"type":"object","properties":{"topic":{"type":"string"}},"required":["topic"]},"count":{"type":"integer","minimum":1}}}`)}}
	manual := toolHelp(tool)
	for _, want := range []string{`"enum":["small","large"]`, `"default":"small"`, `"required":["topic"]`, `"minimum":1`} {
		if !strings.Contains(manual, want) {
			t.Errorf("help omits %s:\n%s", want, manual)
		}
	}
}

func TestMCPFSOversizedOptionTable(t *testing.T) {
	// mcpfs shell-quotes every property name in the generated option table.
	name := strings.Repeat("'", 17000)
	tool := Tool{Tool: &mcp.Tool{Name: "check", InputSchema: map[string]any{
		"type": "object", "properties": map[string]any{
			name:      map[string]any{"type": "boolean"},
			"enabled": map[string]any{"type": "boolean"},
		},
	}}}
	_, _, _, err := parseToolArgs(tool, []string{"--enabled"}, nil)
	var usage mcpfsUsageError
	if !errors.As(err, &usage) || !strings.Contains(usage.Error(), "Pass a JSON object") {
		t.Fatalf("named option error = %v", err)
	}
	if got, _, _, err := parseToolArgs(tool, []string{`{"enabled":true}`}, nil); err != nil || string(got) != `{"enabled":true}` {
		t.Fatalf("positional arguments = %s, %v", got, err)
	}
}

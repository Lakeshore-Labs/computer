package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Lakeshore-Labs/gbash/commands"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPFSRunTool(t *testing.T) {
	text := &mcp.TextContent{Text: "first\nsecond\r\nlast"}
	annotated := &mcp.TextContent{Text: "note", Annotations: &mcp.Annotations{Audience: []mcp.Role{"user"}}}
	tests := []struct {
		name   string
		result *mcp.CallToolResult
		pretty bool
		want   string
		code   int
	}{
		{name: "verbatim", result: &mcp.CallToolResult{Content: []mcp.Content{text}}, pretty: true, want: text.Text},
		{name: "structured string", result: &mcp.CallToolResult{Content: []mcp.Content{text}, StructuredContent: "first\nsecond"}, want: "\"first\\nsecond\"\n"},
		{name: "single key result remains wrapped", result: &mcp.CallToolResult{StructuredContent: map[string]any{"result": []int{1}}}, pretty: true, want: "{\n  \"result\": [\n    1\n  ]\n}\n"},
		{name: "annotated text", result: &mcp.CallToolResult{Content: []mcp.Content{annotated}}, want: "[{\"type\":\"text\",\"text\":\"note\",\"annotations\":{\"audience\":[\"user\"]}}]\n"},
		{name: "binary content", result: &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{Data: []byte{1, 2}, MIMEType: "image/png"}}}, want: "[{\"type\":\"image\",\"mimeType\":\"image/png\",\"data\":\"AQI=\"}]\n"},
		{name: "empty content", result: &mcp.CallToolResult{}, want: "[]\n"},
		{name: "tool error", result: &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "failure"}}, StructuredContent: map[string]any{"result": "detail"}}, want: "{\"_meta\":{\"io.modelcontextprotocol/serverInfo\":{\"name\":\"test-server\",\"version\":\"\"}},\"content\":[{\"type\":\"text\",\"text\":\"failure\"}],\"structuredContent\":{\"result\":\"detail\"},\"isError\":true,\"resultType\":\"complete\"}\n", code: 1},
		{name: "RPC error", code: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			tool := Tool{Tool: &mcp.Tool{Name: "test", InputSchema: map[string]any{"type": "object"}}}
			server := mcp.NewServer(&mcp.Implementation{Name: "test-server"}, nil)
			if tt.result != nil {
				server.AddTool(tool.Tool, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					var args map[string]int
					if err := json.Unmarshal(req.Params.Arguments, &args); err != nil || args["test"] != 42 {
						return nil, errors.New("incorrect arguments")
					}
					return tt.result, nil
				})
			}
			clientTransport, serverTransport := mcp.NewInMemoryTransports()
			if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
				t.Fatal(err)
			}
			session, err := mcp.NewClient(&mcp.Implementation{Name: "test-client"}, nil).Connect(ctx, clientTransport, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = session.Close() })

			var stdout, stderr bytes.Buffer
			err = runTool(ctx, session, tool, json.RawMessage(`{"test":42}`), tt.pretty, &commands.Invocation{Stdout: &stdout, Stderr: &stderr})
			if tt.code != 0 {
				var exit *commands.ExitError
				if !errors.As(err, &exit) || exit.Code != tt.code {
					t.Fatalf("runTool returned %v, want exit %d", err, tt.code)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr = %q", stderr.String())
			}
			if tt.result == nil {
				var diagnostic struct {
					Error struct{ Message string }
				}
				if err := json.Unmarshal(stdout.Bytes(), &diagnostic); err != nil ||
					diagnostic.Error.Message != `Mcp error: -32602: unknown tool "test"` {
					t.Fatalf("RPC error stdout = %q", stdout.String())
				}
			} else if stdout.String() != tt.want {
				t.Fatalf("stdout = %q, want %q", stdout.String(), tt.want)
			}
		})
	}
}

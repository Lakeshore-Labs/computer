package computer

import (
	"context"
	"encoding/json"
	"io"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPToolPromptInput(t *testing.T) {
	c := newComputer(t, Config{MCPRoot: "/mcp", Tools: testTools(t, func(server *mcp.Server) {
		for name, schema := range map[string]string{
			"empty": `{"type":"object"}`,
			"input": `{"type":"object","properties":{"name":{"type":"string"}}}`,
		} {
			server.AddTool(&mcp.Tool{Name: name, InputSchema: json.RawMessage(schema)},
				func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{Content: []mcp.Content{
						&mcp.TextContent{Text: "called with " + string(req.Params.Arguments) + "\n"},
					}}, nil
				})
		}
	})})
	keys, s, _, _ := promptOn(t, c)
	t.Cleanup(func() { _, _ = io.WriteString(keys, "\x03") })

	io.WriteString(keys, "/mcp/tools/empty\r")
	s.expect(t, "\r\ncalled with {}\r\n")
	s.expect(t, "$ ")

	io.WriteString(keys, `printf '{"name":"piped"}' | /mcp/tools/empty`+"\r")
	s.expect(t, "\r\ncalled with {\"name\":\"piped\"}\r\n")
	s.expect(t, "$ ")

	io.WriteString(keys, `printf '{"name":"redirected"}' > input.json; /mcp/tools/empty < input.json`+"\r")
	s.expect(t, "\r\ncalled with {\"name\":\"redirected\"}\r\n")
	s.expect(t, "$ ")

	io.WriteString(keys, "/mcp/tools/input\r")
	io.WriteString(keys, `{"name":"typed"}`+"\r\x04")
	s.expect(t, "\r\ncalled with {\"name\":\"typed\"}\r\n")
}

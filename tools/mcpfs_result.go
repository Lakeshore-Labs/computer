package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/Lakeshore-Labs/gbash/commands"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// runTool uses the mcpfs script's output contract for a direct tool invocation.
func runTool(ctx context.Context, session *mcp.ClientSession, tool Tool, arguments json.RawMessage, pretty bool, inv *commands.Invocation) error {
	if len(arguments) == 0 {
		arguments = json.RawMessage("{}")
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool.Name, Arguments: arguments})
	failed := err != nil
	var output any
	switch {
	case err != nil:
		message := err.Error()
		var rpc *jsonrpc.Error
		if errors.As(err, &rpc) {
			message = fmt.Sprintf("Mcp error: %d: %s", rpc.Code, rpc.Message)
			var data bytes.Buffer
			if json.Compact(&data, rpc.Data) == nil {
				message += "(" + data.String() + ")"
			}
		}
		output = map[string]any{"error": map[string]string{"message": message}}
	case result.IsError:
		failed = true
		output = result
	case result.StructuredContent != nil:
		// The SDK decodes this into any, dropping the distinction between a wire null and an absent field.
		output = result.StructuredContent
	default:
		if len(result.Content) == 1 {
			if text, ok := result.Content[0].(*mcp.TextContent); ok && text.Annotations == nil {
				_, err := io.WriteString(inv.Stdout, text.Text)
				if errors.Is(err, io.ErrClosedPipe) {
					return nil
				}
				return err
			}
		}
		output = result.Content
	}

	encoder := json.NewEncoder(inv.Stdout)
	encoder.SetEscapeHTML(false)
	if pretty {
		encoder.SetIndent("", "  ")
	}
	if err := encoder.Encode(output); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		return err
	}
	if failed {
		return &commands.ExitError{Code: 1}
	}
	return nil
}

package computer

import (
	"context"
	"strings"
	"testing"

	"github.com/Lakeshore-Labs/computer/tools"
	"github.com/Lakeshore-Labs/gbash"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPToolPaths(t *testing.T) {
	source := func(name string) tools.Source {
		return tools.Source{Name: name, Session: testSession(t, func(server *mcp.Server) {
			mcp.AddTool(server, &mcp.Tool{Name: "notes_listNotes", Description: "List the notes."},
				func(_ context.Context, _ *mcp.CallToolRequest, in struct {
					MinID int `json:"minId"`
				}) (*mcp.CallToolResult, map[string]any, error) {
					return nil, map[string]any{"result": []any{name, in.MinID}}, nil
				})
		})}
	}
	c := newComputer(t, Config{MCPRoot: "/catalog", Tools: []tools.Source{
		source("notes"), source("tools"),
	}})
	for script, want := range map[string]string{
		`cd /catalog/tools && bash notes:notes_listNotes --minId=2`:           "notes:2",
		`PATH=/catalog/tools:$PATH notes:notes_listNotes --minId=2`:           "notes:2",
		`bash /catalog/notes/tools/notes_listNotes --minId=2`:                 "notes:2",
		`/catalog/notes/tools/notes_listNotes --minId=2`:                      "notes:2",
		`/catalog/tools/notes:notes_listNotes '{"minId":2}'`:                  "notes:2",
		`printf '{"minId":2}' | /catalog/~server-tools/tools/notes_listNotes`: "tools:2",
		`cd /catalog/tools && ./tools:notes_listNotes --pretty --minId 2`:     "tools:2",
	} {
		if got := run(t, c, script+` | jq -r '.result | join(":")'`); got != want {
			t.Errorf("%s: %q, want %q", script, got, want)
		}
	}
	if got := run(t, c, `/catalog/search --tools 'list the notes'`); got != "tools/notes:notes_listNotes\ntools/tools:notes_listNotes" {
		t.Errorf("search: %q", got)
	}
	if got := run(t, c, `ls /catalog/tools`); strings.Contains("\n"+got+"\n", "\nnotes_listNotes\n") {
		t.Errorf("ambiguous tool in %q", got)
	}
}

func TestMCPToolDirectoryRefresh(t *testing.T) {
	var server *mcp.Server
	c := newComputer(t, Config{MCPRoot: "/mcp", Tools: testTools(t, func(s *mcp.Server) {
		server = s
		listNotes(s)
	})})
	res, err := c.Exec(t.Context(), &gbash.ExecutionRequest{Script: `cat /mcp/tools/notes_listNotes; /mcp/tools/notes_listNotes --help`})
	if err != nil || res.ExitCode != 0 || !strings.Contains(res.Stdout, "--minId") {
		t.Fatalf("reading the tool manual: %v, %v", res, err)
	}
	if msg, _ := fail(t, c, `echo changed > /mcp/tools/notes_listNotes`); !refusedAsReadOnly(msg) {
		t.Errorf("writing a tool: %q", msg)
	}
	server.RemoveTools("notes_listNotes")
	countTasks(server)
	if got := run(t, c, `ls /mcp/tools && /mcp/tools/count_all '{}' | jq .count`); got != "count_all\n7" {
		t.Errorf("updated listing: %q", got)
	}
}

func TestMCPToolPathsWithCustomPATH(t *testing.T) {
	for _, bin := range []string{"/bin", "/tool's bin", "::"} {
		t.Run(bin, func(t *testing.T) {
			c := newComputer(t, Config{MCPRoot: "/mcp", Tools: testTools(t, countTasks),
				Options: []gbash.Option{gbash.WithBaseEnv(map[string]string{"PATH": bin})}})
			got := run(t, c, `PATH=/elsewhere; /mcp/search count && /mcp/tools/count_all '{}'`)
			if got != "tools/count_all\n{\"count\":7}" {
				t.Fatalf("got %q", got)
			}
		})
	}
}

func TestMCPRootRejectsAmbiguousMountPoints(t *testing.T) {
	for _, root := range []string{"tools", "/", "/mcp ", "/mcp/../work", "/work", "/work/sub"} {
		c, err := New(Config{MCPRoot: root, Mounts: []Mount{{Guest: "/work/sub", Host: t.TempDir()}}})
		if err == nil {
			_ = c.Close()
			t.Errorf("accepted MCPRoot %q", root)
		}
	}
}

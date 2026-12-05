package tools

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/Lakeshore-Labs/gbash/commands"
	"github.com/spf13/afero"
)

// component encodes one MCP name as mcpfs does. The encoded name is also safe to
// quote as a single shell word, regardless of the server-supplied name.
func component(name string) string {
	if name == "" {
		return "~empty"
	}
	var b strings.Builder
	const hex = "0123456789ABCDEF"
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '_', c == '-', c == '.' && name != "." && name != "..":
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return boundedComponent(b.String())
}

func boundedComponent(name string) string {
	if len(name) > 255 {
		return fmt.Sprintf("~sha256-%x", sha256.Sum256([]byte(name)))
	}
	return name
}

// MountCatalog registers the shell command and returns the files for this listing.
// Each session gets its own snapshot, so a catalog refresh cannot retarget an
// invocation that has already started.
func MountCatalog(root string, registry *commands.Registry, sources []Source, listed []Tool) (afero.Fs, error) {
	driver := "computer-mcp-invoke"
	for _, exists := registry.Lookup(driver); exists; _, exists = registry.Lookup(driver) {
		driver += "-tools"
	}
	files := afero.NewMemMapFs()
	labels := make([]string, len(sources))
	dirs := make([]string, len(sources))
	seen := map[string]bool{}
	for i, src := range sources {
		if src.Name == "" {
			if len(sources) > 1 {
				return nil, fmt.Errorf("MCP tool directory: each of several servers needs a name")
			}
			continue
		}
		label := component(src.Name)
		if seen[label] {
			return nil, fmt.Errorf("MCP tool directory: duplicate server name %q", src.Name)
		}
		seen[label] = true
		dir := label
		switch dir {
		case "search", "tools", "skills", "resources":
			dir = "~server-" + dir
		}
		labels[i], dirs[i] = label, dir
		if err := files.MkdirAll("/"+dir, 0o755); err != nil {
			return nil, err
		}
	}
	count := map[string]int{}
	for _, t := range listed {
		count[t.Name]++
	}
	merged := map[string]Tool{}
	byPath := map[string]Tool{}
	write := func(file, script string) error {
		p := "/" + file
		if err := files.MkdirAll(path.Dir(p), 0o755); err != nil {
			return err
		}
		return afero.WriteFile(files, p, []byte(script), 0o555)
	}
	// gbash resolves a shebang interpreter from its command registry. The
	// interpreter receives the script path as argv[0], even with a custom PATH.
	// An explicit "bash <tool>" invocation re-enters through the same interpreter.
	header := "#!/usr/bin/env " + driver + `
case "$0" in
  /*) exec "$0" "$@" ;;
  *)  exec "./$0" "$@" ;;
esac
`
	for _, t := range listed {
		name := component(t.Name)
		canonical := path.Join(dirs[t.Source], "tools", name)
		if _, exists := byPath[canonical]; exists {
			return nil, fmt.Errorf("MCP tool directory: duplicate tool path %q", canonical)
		}
		byPath[canonical] = t
		// Metadata is data. Prefix each line with a comment, after the exec.
		help := strings.TrimSuffix(toolHelp(t), "\n")
		script := header + "# " + strings.ReplaceAll(help, "\n", "\n# ") + "\n"
		if err := write(canonical, script); err != nil {
			return nil, err
		}
		if count[t.Name] > 1 {
			name = boundedComponent(labels[t.Source] + ":" + name)
		}
		alias := path.Join("tools", name)
		merged[alias] = t
		if alias != canonical {
			if err := write(alias, script); err != nil {
				return nil, err
			}
		}
	}
	if err := write("search", header); err != nil {
		return nil, err
	}
	cmd := commands.DefineCommand(driver, func(ctx context.Context, inv *commands.Invocation) error {
		if len(inv.Args) == 0 {
			return commands.Exitf(inv, 2, "%s requires a tool path", driver)
		}
		script := inv.Args[0]
		if !path.IsAbs(script) {
			script = path.Join(inv.Cwd, script)
		}
		key, mounted := strings.CutPrefix(path.Clean(script), root+"/")
		if !mounted {
			return commands.Exitf(inv, 1, "unknown MCP tool path %q", script)
		}
		call := *inv
		call.Args = inv.Args[1:]
		if key == "search" {
			return searchTools(&call, merged)
		}
		tool, ok := byPath[key]
		if !ok {
			tool, ok = merged[key]
		}
		if !ok {
			return commands.Exitf(inv, 1, "unknown MCP tool path %q", key)
		}
		args, pretty, help, err := parseToolArgs(tool, call.Args, inv.Stdin)
		if err != nil {
			var usage mcpfsUsageError
			if errors.As(err, &usage) {
				return commands.Exitf(inv, 2, "%v\nRun this tool with --help for usage.", err)
			}
			return commands.Exitf(inv, 1, "mcpfs: %v", err)
		}
		if help {
			_, err := io.WriteString(inv.Stdout, toolHelp(tool))
			return err
		}
		return runTool(ctx, sources[tool.Source].Session, tool, args, pretty, &call)
	})
	return afero.NewReadOnlyFs(files), registry.Register(cmd)
}

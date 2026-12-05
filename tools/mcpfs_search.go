package tools

import (
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/Lakeshore-Labs/gbash/commands"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

func searchTools(inv *commands.Invocation, merged map[string]Tool) error {
	const usage = "Usage: search [--tools] [--resources] [--skills] [--] QUERY\n" +
		"Search names and descriptions for a case-insensitive literal substring.\n" +
		"Print matching paths relative to the mount root."

	var query *string
	options, tools, otherScopes := true, false, false
	for _, arg := range inv.Args {
		if !utf8.ValidString(arg) {
			return commands.Exitf(inv, 1, "mcpfs: search arguments must be UTF-8")
		}
		if options {
			switch arg {
			case "-h", "--help":
				_, err := fmt.Fprintln(inv.Stdout, usage)
				return err
			case "--":
				options = false
				continue
			case "--tools":
				tools = true
				continue
			case "--resources", "--skills":
				otherScopes = true
				continue
			}
			if strings.HasPrefix(arg, "-") {
				return commands.Exitf(inv, 1, "mcpfs: unknown search option %s\n%s", arg, usage)
			}
		}
		if query != nil {
			return commands.Exitf(inv, 1, "mcpfs: %s", usage)
		}
		query = &arg
	}
	if query == nil || *query == "" {
		return commands.Exitf(inv, 1, "mcpfs: %s", usage)
	}
	if otherScopes && !tools {
		return nil
	}
	lower := cases.Lower(language.Und)
	needle := lower.String(*query)
	for _, relative := range sortedKeys(merged) {
		tool := merged[relative]
		if strings.Contains(lower.String(path.Base(relative)), needle) ||
			strings.Contains(lower.String(tool.Name), needle) ||
			strings.Contains(lower.String(tool.Description), needle) {
			if _, err := fmt.Fprintln(inv.Stdout, relative); err != nil {
				return err
			}
		}
	}
	return nil
}

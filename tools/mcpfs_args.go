package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	mcpfsInputLimit    = 8 * 1024 * 1024
	mcpfsMetadataLimit = 64 * 1024
)

type mcpfsUsageError string

func (err mcpfsUsageError) Error() string { return string(err) }

func parseToolArgs(tool Tool, args []string, stdin io.Reader) (json.RawMessage, bool, bool, error) {
	options := mcpfsToolOptions(mcpfsSchema(tool.InputSchema), false)
	type field struct{ name, hint, value string }
	var fields []field
	var raw string
	hasRaw, pretty, prettySet, local := false, false, false, true
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if local {
			switch arg {
			case "--help":
				return nil, pretty, true, nil
			case "--":
				local = false
				continue
			}
		}
		name, value, inline := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		if local && name == "help" && strings.HasPrefix(arg, "--") {
			return nil, false, false, mcpfsUsageError("--help takes no value")
		}
		if !strings.HasPrefix(arg, "--") {
			if len(fields) > 0 {
				return nil, false, false, mcpfsUsageError("expected an option of the form --name VALUE or --name=VALUE")
			}
			if hasRaw {
				return nil, false, false, mcpfsUsageError("Pass one JSON object, or use --name VALUE options")
			}
			raw, hasRaw = arg, true
			continue
		}
		if name == "" {
			return nil, false, false, mcpfsUsageError("expected a name after --")
		}
		next := ""
		if i+1 < len(args) {
			next = args[i+1]
		}
		if local && name == "pretty" {
			if prettySet {
				return nil, false, false, mcpfsUsageError("duplicate option --pretty")
			}
			prettySet = true
			if !inline {
				value = "true"
				if next == "true" || next == "false" {
					i++
					value = next
				}
			}
			if value != "true" && value != "false" {
				return nil, false, false, mcpfsUsageError("--pretty expects true or false")
			}
			pretty = value == "true"
			continue
		}
		if hasRaw {
			return nil, false, false, mcpfsUsageError("Pass one JSON object, or use --name VALUE options")
		}
		hint, known := options.hints[name]
		if !known {
			hint = options.fallback
		}
		if hint == mcpfsJSONOnly {
			return nil, false, false, mcpfsUsageError(fmt.Sprintf("cannot infer the type of --%s. Pass a JSON object on stdin or as a positional argument", name))
		}
		if !inline {
			switch {
			case i+1 < len(args) && !strings.HasPrefix(next, "--"):
				i++
				value = next
			case mcpfsAllows(hint, "boolean"):
				value = "true"
			default:
				return nil, false, false, mcpfsUsageError(fmt.Sprintf("--%s needs a value. Use --%s=VALUE for a value starting with --", name, name))
			}
		}
		fields = append(fields, field{name, hint, value})
	}

	if len(fields) > 0 {
		object := make(map[string]json.RawMessage, len(fields))
		size := 2 // braces
		for _, field := range fields {
			if _, exists := object[field.name]; exists {
				return nil, false, false, fmt.Errorf("duplicate option --%s", field.name)
			}
			if len(field.name)+len(field.value) > mcpfsInputLimit {
				return nil, false, false, fmt.Errorf("tool arguments exceed 8 MiB")
			}
			value, err := mcpfsOptionValue(field.name, field.hint, field.value)
			if err != nil {
				return nil, false, false, err
			}
			key, _ := json.Marshal(field.name)
			size += len(key) + len(value) + 1
			if len(object) > 0 {
				size++
			}
			if size > mcpfsInputLimit {
				return nil, false, false, fmt.Errorf("tool arguments exceed 8 MiB")
			}
			object[field.name] = value
		}
		encoded, err := json.Marshal(object)
		return encoded, pretty, false, err
	}

	if len(raw) > mcpfsInputLimit {
		return nil, false, false, fmt.Errorf("tool arguments exceed 8 MiB")
	}
	data := []byte(raw)
	fromStdin := !hasRaw || raw == "-"
	if !hasRaw && options.empty && mcpfsTerminalInput(stdin) {
		return json.RawMessage("{}"), pretty, false, nil
	}
	if fromStdin && stdin != nil {
		var err error
		data, err = io.ReadAll(io.LimitReader(stdin, mcpfsInputLimit+1))
		if err != nil {
			return nil, false, false, fmt.Errorf("reading tool arguments: %w", err)
		}
	} else if fromStdin {
		data = nil
	}
	if len(data) > mcpfsInputLimit {
		return nil, false, false, fmt.Errorf("tool arguments exceed 8 MiB")
	}
	if !hasRaw && len(data) == 0 && options.empty {
		data = []byte("{}")
	}
	trimmed := bytes.Trim(data, " \t\r\n")
	if len(trimmed) == 0 || trimmed[0] != '{' || !utf8.Valid(data) || !json.Valid(data) {
		if fromStdin {
			return nil, false, false, fmt.Errorf("expected a JSON object on stdin; use {} for a call with no arguments")
		}
		return nil, false, false, fmt.Errorf("expected a JSON object")
	}
	return data, pretty, false, nil
}

// gbash wraps stdin in shell descriptors and exposes their reader through UnderlyingReader.
func mcpfsTerminalInput(reader io.Reader) bool {
	for range 32 {
		if tty, ok := reader.(interface{ IsTerminal() bool }); ok && tty.IsTerminal() {
			return true
		}
		if redirect, ok := reader.(interface{ RedirectPath() string }); ok && redirect.RedirectPath() == "/dev/tty" {
			return true
		}
		wrapped, ok := reader.(interface{ UnderlyingReader() io.Reader })
		if !ok {
			return false
		}
		reader = wrapped.UnderlyingReader()
	}
	return false
}

const (
	mcpfsAuto      = "auto"
	mcpfsForbidden = "forbidden"
	mcpfsJSONOnly  = "json-only"
)

func mcpfsAllows(hint, kind string) bool {
	return strings.Contains("|"+hint+"|", "|"+kind+"|")
}

func mcpfsOptionValue(name, hint, text string) (json.RawMessage, error) {
	if !utf8.ValidString(name) || !utf8.ValidString(text) || strings.ContainsRune(name, 0) {
		return nil, fmt.Errorf("option name and value must be valid UTF-8, and the name cannot contain NUL")
	}
	if hint == mcpfsForbidden {
		return nil, fmt.Errorf("unknown option --%s", name)
	}
	if hint != "string" {
		var compact bytes.Buffer
		if json.Compact(&compact, []byte(text)) == nil {
			raw := compact.Bytes()
			kind := mcpfsJSONType(raw)
			if hint == mcpfsAuto || mcpfsAllows(hint, kind) ||
				kind == "integer" && mcpfsAllows(hint, "number") ||
				kind == "number" && mcpfsAllows(hint, "integer") && mcpfsIntegral(raw) {
				// Marshal once here so the aggregate size accounts for the same string escaping as json.Marshal.
				return json.Marshal(json.RawMessage(raw))
			}
		}
	}
	if hint == mcpfsAuto || mcpfsAllows(hint, "string") {
		return json.Marshal(text)
	}
	return nil, fmt.Errorf("--%s expects a JSON value of type %s", name, strings.ReplaceAll(hint, "|", " or "))
}

func mcpfsJSONType(raw []byte) string {
	switch raw[0] {
	case '"':
		return "string"
	case '[':
		return "array"
	case '{':
		return "object"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	default:
		if bytes.ContainsAny(raw, ".eE") {
			return "number"
		}
		return "integer"
	}
}

func mcpfsIntegral(raw []byte) bool {
	number, err := strconv.ParseFloat(string(raw), 64)
	return err == nil && math.Trunc(number) == number
}

type mcpfsOptions struct {
	hints        map[string]string
	required     map[string]bool
	descriptions map[string]string
	fallback     string
	empty        bool
	limited      bool
}

func mcpfsSchema(schema any) map[string]any {
	// Normalize Go-constructed schemas as JSON. For a large SDK listing, analyze
	// its already decoded fields without copying descriptions or unused definitions.
	if object, ok := schema.(map[string]any); ok {
		remaining := mcpfsMetadataLimit
		if !mcpfsHelpFits(object, &remaining, 0) {
			return object
		}
	}
	raw, ok := schema.(json.RawMessage)
	if !ok {
		var err error
		raw, err = json.Marshal(schema)
		if err != nil {
			return nil
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var object map[string]any
	if decoder.Decode(&object) != nil {
		return nil
	}
	return object
}

func mcpfsToolOptions(root map[string]any, includeHelp bool) mcpfsOptions {
	limited := mcpfsOptions{fallback: mcpfsJSONOnly, limited: true, empty: mcpfsEmptyInput(root)}
	if root == nil {
		return limited
	}
	options := limited
	options.hints = make(map[string]string)
	options.required = make(map[string]bool)
	options.descriptions = make(map[string]string)
	composed := mcpfsComposed(root)
	properties := make(map[string][]any)
	work := mcpfsMetadataLimit
	clauses := []map[string]any{root}
	for i := 0; i < len(clauses); i++ {
		clause := clauses[i]
		for name, spec := range mcpfsMap(clause["properties"]) {
			work -= len(name) + 1
			if work < 0 {
				return limited
			}
			properties[name] = append(properties[name], spec)
		}
		if includeHelp {
			for _, item := range mcpfsArray(clause["required"]) {
				if name, ok := item.(string); ok {
					options.required[name] = true
				}
			}
		}
		children := mcpfsArray(clause["allOf"])
		work -= len(children)
		if work < 0 {
			return limited
		}
		for _, item := range children {
			clauses = append(clauses, mcpfsMap(item))
		}
	}
	for name, specs := range properties {
		hint := mcpfsPropertyType(specs, root, composed, &work)
		if work < 0 {
			return limited
		}
		if name == "" || strings.ContainsAny(name, "=\x00") {
			continue
		}
		options.hints[name] = hint
		if !includeHelp {
			continue
		}
		for _, spec := range specs {
			if description, ok := mcpfsMap(spec)["description"].(string); ok {
				options.descriptions[name] = description
				break
			}
		}
	}
	if !composed {
		if root["additionalProperties"] == false {
			options.fallback = mcpfsForbidden
		} else {
			options.fallback = mcpfsPropertyType([]any{root["additionalProperties"]}, root, false, &work)
		}
	}
	// Count the generated shell cases, including the fallback and quoted names.
	tableSize := len("*) value_type='' ;;\n") + len(options.fallback)
	for name, hint := range options.hints {
		if hint != options.fallback {
			tableSize += len("'') value_type='' ;;\n") + len(name) + 3*strings.Count(name, "'") + len(hint)
		}
	}
	if work < 0 || tableSize > mcpfsMetadataLimit {
		return limited
	}
	options.limited = false
	return options
}

func mcpfsMap(node any) map[string]any {
	value, _ := node.(map[string]any)
	return value
}

func mcpfsArray(node any) []any {
	value, _ := node.([]any)
	return value
}

func mcpfsEmptyInput(root map[string]any) bool {
	if root["type"] != "object" {
		return false
	}
	for key, value := range root {
		switch key {
		case "type", "$schema", "$id", "$comment", "$defs", "definitions", "title", "description", "default", "examples", "deprecated", "readOnly", "writeOnly":
		case "properties", "patternProperties":
			fields, ok := value.(map[string]any)
			if !ok || len(fields) != 0 {
				return false
			}
		case "required":
			items, ok := value.([]any)
			if !ok || len(items) != 0 {
				return false
			}
		case "additionalProperties":
			if _, ok := value.(bool); !ok {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func mcpfsComposed(node map[string]any) bool {
	for _, keyword := range []string{"$ref", "$dynamicRef", "$recursiveRef", "allOf", "anyOf", "oneOf", "if", "not", "dependencies", "dependentSchemas", "dependentRequired", "unevaluatedProperties"} {
		if _, ok := node[keyword]; ok {
			return true
		}
	}
	return len(mcpfsMap(node["patternProperties"])) > 0
}

func mcpfsPropertyType(specs []any, root map[string]any, composed bool, work *int) string {
	var hints []string
	for _, spec := range specs {
		budget := 64
		if hint := mcpfsInferType(mcpfsMap(spec), root, &budget, work); hint != "" {
			hints = append(hints, hint)
		}
		composed = composed || mcpfsComposed(mcpfsMap(spec))
	}
	if hint := mcpfsAgree(hints); hint != "" {
		return hint
	}
	if composed {
		return mcpfsJSONOnly
	}
	return mcpfsAuto
}

func mcpfsAgree(hints []string) string {
	if len(hints) == 0 {
		return ""
	}
	for _, hint := range hints[1:] {
		if hint != hints[0] {
			return ""
		}
	}
	return hints[0]
}

func mcpfsInferType(node, root map[string]any, budget, work *int) string {
	*budget -= 1
	*work -= 1
	if *budget < 0 || *work < 0 {
		return ""
	}
	var hints []string
	if hint := mcpfsDirectType(node, root, budget, work); hint != "" {
		hints = append(hints, hint)
	}
	children := mcpfsArray(node["allOf"])
	*work -= len(children)
	if *work < 0 {
		return ""
	}
	for _, child := range children {
		if hint := mcpfsInferType(mcpfsMap(child), root, budget, work); hint != "" {
			hints = append(hints, hint)
		}
	}
	return mcpfsAgree(hints)
}

func mcpfsDirectType(node, root map[string]any, budget, work *int) string {
	var types []string
	switch value := node["type"].(type) {
	case string:
		return mcpfsDeclaredType(value)
	case []any:
		*work -= len(value)
		if *work < 0 {
			return ""
		}
		for _, item := range value {
			kind := mcpfsDeclaredType(item)
			if kind == "" {
				return ""
			}
			types = append(types, kind)
		}
	default:
		if ref, ok := node["$ref"].(string); ok && strings.HasPrefix(ref, "#") {
			*work -= len(ref) - 1
			if *work < 0 {
				return ""
			}
			return mcpfsInferType(mcpfsMap(mcpfsPointer(root, ref[1:])), root, budget, work)
		}
		choices := mcpfsArray(node["oneOf"])
		if choices == nil {
			choices = mcpfsArray(node["anyOf"])
		}
		if choices != nil {
			*work -= len(choices)
			if *work < 0 {
				return ""
			}
			for _, choice := range choices {
				hint := mcpfsInferType(mcpfsMap(choice), root, budget, work)
				if hint == "" {
					return ""
				}
				types = append(types, strings.Split(hint, "|")...)
			}
		} else if values := mcpfsArray(node["enum"]); values != nil {
			*work -= len(values)
			if *work < 0 {
				return ""
			}
			for _, value := range values {
				types = append(types, mcpfsSchemaValueType(value))
			}
		} else if value, ok := node["const"]; ok {
			return mcpfsSchemaValueType(value)
		}
	}
	slices.Sort(types)
	return strings.Join(slices.Compact(types), "|")
}

func mcpfsSchemaValueType(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case json.Number:
		return mcpfsJSONType([]byte(v))
	case float64:
		number, _ := json.Marshal(v)
		if len(number) > 0 {
			return mcpfsJSONType(number)
		}
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return ""
}

func mcpfsDeclaredType(value any) string {
	kind, _ := value.(string)
	switch kind {
	case "array", "boolean", "integer", "null", "number", "object", "string":
		return kind
	}
	return ""
}

func mcpfsPointer(root any, path string) any {
	if path == "" {
		return root
	}
	if !strings.HasPrefix(path, "/") {
		return nil
	}
	for _, part := range strings.Split(path[1:], "/") {
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		switch node := root.(type) {
		case map[string]any:
			root = node[part]
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(node) || strconv.Itoa(i) != part {
				return nil
			}
			root = node[i]
		default:
			return nil
		}
	}
	return root
}

// Check the size of decoded MCP metadata before marshaling or sorting it for display.
func mcpfsHelpFits(value any, remaining *int, depth int) bool {
	*remaining -= 1
	if depth > 128 || *remaining < 0 {
		return false
	}
	switch v := value.(type) {
	case string:
		*remaining -= len(v)
	case json.RawMessage:
		*remaining -= len(v)
	case map[string]any:
		for key, child := range v {
			*remaining -= len(key)
			if !mcpfsHelpFits(child, remaining, depth+1) {
				return false
			}
		}
	case []any:
		for _, child := range v {
			if !mcpfsHelpFits(child, remaining, depth+1) {
				return false
			}
		}
	case []string:
		for _, child := range v {
			*remaining -= 1 + len(child)
			if *remaining < 0 {
				return false
			}
		}
	}
	return *remaining >= 0
}

func toolHelp(tool Tool) string {
	const short = "USAGE\n  Pass a JSON object as an argument or pipe it on stdin.\n  Use --pretty to indent JSON output.\n\nDetailed help omitted because the tool metadata exceeds the display or option limit.\n"
	remaining := mcpfsMetadataLimit - len(tool.Description) - len(tool.Name)
	if !mcpfsHelpFits(tool.InputSchema, &remaining, 0) || !mcpfsHelpFits(tool.OutputSchema, &remaining, 0) {
		return short
	}
	options := mcpfsToolOptions(mcpfsSchema(tool.InputSchema), true)
	if options.limited {
		return short
	}
	var help strings.Builder
	name := component(tool.Name)
	description := tool.Description
	if description == "" {
		description = "No description supplied."
	}
	fmt.Fprintf(&help, "NAME\n  %s\n\nDESCRIPTION\n  %s\n\nSYNOPSIS\n  %s --help\n", name, strings.ReplaceAll(mcpfsVisible(description), "\n", "\n  "), name)
	hasNamed := options.fallback != mcpfsJSONOnly && options.fallback != mcpfsForbidden
	needsJSON := options.fallback == mcpfsJSONOnly
	for _, hint := range options.hints {
		hasNamed = hasNamed || hint != mcpfsJSONOnly
		needsJSON = needsJSON || hint == mcpfsJSONOnly
	}
	if options.empty {
		fmt.Fprintf(&help, "  %s [--pretty]\n", name)
	} else if hasNamed {
		fmt.Fprintf(&help, "  %s [--pretty] TOOL_OPTIONS\n", name)
	}
	fmt.Fprintf(&help, "  %s [--pretty] < input.json\n  %s [--pretty] 'JSON_OBJECT'\n", name, name)
	help.WriteString("\nOPTIONS\n  --help  Show this page.\n  --pretty[=true|false]  Indent JSON output. JSON defaults to one compact line.\n  --  Pass remaining options to the tool. Use -- --pretty=VALUE or -- --help=VALUE.\n\nINPUT SCHEMA\n")
	if needsJSON {
		help.WriteString("  Use a JSON object for inputs without a named option.\n")
	}
	if options.empty {
		help.WriteString("  No declared parameters. A call with no input sends {}.\n")
	}
	for _, field := range sortedKeys(options.hints) {
		hint := options.hints[field]
		if hint == mcpfsJSONOnly {
			continue
		}
		prefix := "--"
		if field == "help" || field == "pretty" {
			prefix = "-- --"
		}
		status := " (optional)"
		if options.required[field] {
			status = " (required)"
		}
		if hint == mcpfsAuto {
			hint = "type unspecified"
		}
		fmt.Fprintf(&help, "  %s%s%s  %s\n", prefix, mcpfsVisible(field), status, strings.ReplaceAll(hint, "|", " or "))
		if description := options.descriptions[field]; description != "" {
			fmt.Fprintf(&help, "    %s\n", strings.ReplaceAll(mcpfsVisible(description), "\n", "\n    "))
		}
		if help.Len() > mcpfsMetadataLimit {
			return short
		}
	}
	switch options.fallback {
	case mcpfsAuto:
		help.WriteString("  The schema allows additional properties.\n")
	case mcpfsForbidden:
		help.WriteString("  The schema forbids additional properties.\n")
	}
	schema, err := json.Marshal(tool.InputSchema)
	if err != nil || len(schema) > mcpfsMetadataLimit-help.Len()-3 {
		return short
	}
	fmt.Fprintf(&help, "  %s\n", mcpfsVisible(string(schema)))
	help.WriteString("\nOUTPUT SCHEMA\n")
	if tool.OutputSchema == nil {
		help.WriteString("  No output schema supplied.\n")
	} else {
		output, err := json.Marshal(tool.OutputSchema)
		if err != nil || len(output) > mcpfsMetadataLimit-help.Len()-3 {
			return short
		}
		fmt.Fprintf(&help, "  %s\n", mcpfsVisible(string(output)))
	}
	if help.Len() > mcpfsMetadataLimit {
		return short
	}
	return help.String()
}

func mcpfsVisible(text string) string {
	var visible strings.Builder
	for _, r := range text {
		if r != '\n' && (unicode.IsControl(r) || unicode.In(r, unicode.Cf)) {
			fmt.Fprintf(&visible, "\\u%04x", r)
		} else {
			visible.WriteRune(r)
		}
	}
	return visible.String()
}

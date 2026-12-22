package mcpclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const maxValidationLines = 8

// rejectURLLoader blocks every external schema $ref (file://, http://,
// https://, etc.) so a hostile MCP server's inputSchema can never read local
// files or trigger network requests; only the in-memory schema resource added
// via AddResource resolves.
type rejectURLLoader struct{}

func (rejectURLLoader) Load(uri string) (any, error) {
	return nil, fmt.Errorf("external schema $ref %q is not allowed", uri)
}

// ValidateArguments parses rawArgs as a JSON object and validates it locally
// against tool.InputSchema using a full JSON Schema validator (Draft 4–2020-12).
// Any syntax or schema failure returns a ValidationError naming the failing
// JSON path and expectation so the caller can fix and retry without sending a
// broken tools/call to the server.
func ValidateArguments(tool Tool, rawArgs []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(rawArgs)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}

	val, err := decodeSingleJSON(trimmed)
	if err != nil {
		return nil, &ValidationError{
			Msg: fmt.Sprintf("invalid JSON arguments for tool %q: %v", tool.Name, err),
		}
	}
	obj, ok := val.(map[string]any)
	if !ok {
		return nil, &ValidationError{
			Msg: fmt.Sprintf("invalid arguments for tool %q: expected a JSON object, got %T", tool.Name, val),
		}
	}

	schemaRaw := bytes.TrimSpace(tool.InputSchema)
	if len(schemaRaw) == 0 || bytes.Equal(schemaRaw, []byte("null")) {
		return obj, nil
	}

	schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaRaw))
	if err != nil {
		return nil, &TransportError{
			Msg: fmt.Sprintf("tool %q returned invalid inputSchema JSON: %v", tool.Name, err),
		}
	}

	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(rejectURLLoader{})
	const schemaURL = "ratchet://tool/input-schema.json"
	if err := compiler.AddResource(schemaURL, schemaDoc); err != nil {
		return nil, &TransportError{
			Msg: fmt.Sprintf("tool %q inputSchema could not be loaded: %v", tool.Name, err),
		}
	}
	sch, err := compiler.Compile(schemaURL)
	if err != nil {
		return nil, &TransportError{
			Msg: fmt.Sprintf("tool %q inputSchema could not be compiled: %v", tool.Name, err),
		}
	}

	if err := sch.Validate(obj); err != nil {
		var ve *jsonschema.ValidationError
		if errors.As(err, &ve) {
			return nil, &ValidationError{Msg: formatValidationError(tool.Name, ve)}
		}
		return nil, &ValidationError{
			Msg: fmt.Sprintf("arguments for tool %q failed validation: %v", tool.Name, err),
		}
	}

	return obj, nil
}

func decodeSingleJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("unexpected trailing tokens after JSON value")
	}
	return v, nil
}

func formatValidationError(toolName string, ve *jsonschema.ValidationError) string {
	var lines []string
	seen := make(map[string]bool)
	if out := ve.DetailedOutput(); out != nil {
		collectOutputLeaves(out, &lines, seen)
	}
	if len(lines) == 0 {
		return fmt.Sprintf("arguments for tool %q failed schema validation: %v", toolName, ve)
	}
	if len(lines) == 1 {
		return fmt.Sprintf("arguments for tool %q failed schema validation: %s", toolName, lines[0])
	}
	var b strings.Builder
	fmt.Fprintf(&b, "arguments for tool %q failed schema validation:", toolName)
	limit := len(lines)
	if limit > maxValidationLines {
		limit = maxValidationLines
	}
	for _, l := range lines[:limit] {
		b.WriteString("\n  - ")
		b.WriteString(l)
	}
	if len(lines) > maxValidationLines {
		fmt.Fprintf(&b, "\n  ... (%d more error(s))", len(lines)-maxValidationLines)
	}
	return b.String()
}

func collectOutputLeaves(u *jsonschema.OutputUnit, out *[]string, seen map[string]bool) {
	if u == nil {
		return
	}
	if len(u.Errors) == 0 {
		if u.Error == nil {
			return
		}
		detail := strings.TrimSpace(u.Error.String())
		if detail == "" {
			return
		}
		path := u.InstanceLocation
		if path == "" {
			path = "$"
		} else if strings.HasPrefix(path, "/") {
			path = "$" + strings.ReplaceAll(path, "/", ".")
		}
		entry := path + ": " + detail
		if !seen[entry] {
			seen[entry] = true
			*out = append(*out, entry)
		}
		return
	}
	for i := range u.Errors {
		collectOutputLeaves(&u.Errors[i], out, seen)
	}
}

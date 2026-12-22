package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
)

const (
	// Exit codes are distinct so bots can react accurately on retries.
	ExitOK          = 0
	ExitUsageConfig = 2
	ExitValidation  = 3
	ExitToolError   = 4
	ExitTransport   = 5

	// ProtocolVersion is the MCP protocol revision requested during initialize.
	ProtocolVersion = "2025-03-26"
	ClientName      = "ratchet-mcp"
	ClientVersion   = "0.1.0"

	// MaxMessageBytes bounds any single JSON-RPC message or HTTP/SSE response.
	MaxMessageBytes = 10 << 20 // 10 MiB

	// MaxToolPages bounds tools/list pagination to guard against cursor loops.
	MaxToolPages = 100

	// MaxServerRequests bounds unsolicited server-to-client JSON-RPC requests
	// refused during a single Call so a hostile server cannot trigger unbounded
	// refusal POSTs or writes.
	MaxServerRequests = 16
)

// UsageConfigError indicates bad CLI usage, invalid mcp.json, unknown/disabled
// server, or missing environment variable (exit code 2).
type UsageConfigError struct {
	Msg string
}

func (e *UsageConfigError) Error() string { return e.Msg }

// ValidationError indicates invalid tool call arguments rejected locally
// against JSON syntax or the tool's inputSchema (exit code 3).
type ValidationError struct {
	Msg string
}

func (e *ValidationError) Error() string { return e.Msg }

// ToolError indicates an MCP tool returned isError: true or a JSON-RPC
// application error (exit code 4).
type ToolError struct {
	Msg string
}

func (e *ToolError) Error() string { return e.Msg }

// TransportError indicates a connection, process, HTTP, framing, oversized
// response, OAuth-only, or timeout error (exit code 5).
type TransportError struct {
	Msg string
}

func (e *TransportError) Error() string { return e.Msg }

// ExitCodeForError maps an error to its documented CLI exit code.
func ExitCodeForError(err error) int {
	if err == nil {
		return ExitOK
	}
	var uc *UsageConfigError
	if errors.As(err, &uc) {
		return ExitUsageConfig
	}
	var ve *ValidationError
	if errors.As(err, &ve) {
		return ExitValidation
	}
	var te *ToolError
	if errors.As(err, &te) {
		return ExitToolError
	}
	var tr *TransportError
	if errors.As(err, &tr) {
		return ExitTransport
	}
	return ExitTransport
}

// JSON-RPC 2.0 wire messages.

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	if len(e.Data) > 0 && string(e.Data) != "null" {
		return fmt.Sprintf("JSON-RPC error %d: %s (%s)", e.Code, e.Message, string(e.Data))
	}
	return fmt.Sprintf("JSON-RPC error %d: %s", e.Code, e.Message)
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// MCP protocol types.

type InitializeParams struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ClientInfo      ClientInfo     `json:"clientInfo"`
}

type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type InitializeResult struct {
	ProtocolVersion string          `json:"protocolVersion"`
	Capabilities    json.RawMessage `json:"capabilities,omitempty"`
	ServerInfo      ServerInfo      `json:"serverInfo,omitempty"`
	Instructions    string          `json:"instructions,omitempty"`
}

type ServerInfo struct {
	Name    string `json:"name,omitempty"`
	Version string `json:"version,omitempty"`
}

type Tool struct {
	Name         string          `json:"name"`
	Title        string          `json:"title,omitempty"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"inputSchema,omitempty"`
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
	Annotations  json.RawMessage `json:"annotations,omitempty"`
}

type ToolsListResult struct {
	Tools      []Tool `json:"tools"`
	NextCursor string `json:"nextCursor,omitempty"`
}

type CallToolResult struct {
	Content           []ContentBlock  `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
}

type ContentBlock struct {
	Type        string            `json:"type"`
	Text        string            `json:"text,omitempty"`
	Data        string            `json:"data,omitempty"`
	MIMEType    string            `json:"mimeType,omitempty"`
	URI         string            `json:"uri,omitempty"`
	Name        string            `json:"name,omitempty"`
	Description string            `json:"description,omitempty"`
	Resource    *EmbeddedResource `json:"resource,omitempty"`
}

type EmbeddedResource struct {
	URI      string `json:"uri,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

// Transport exchanges JSON-RPC 2.0 messages with a single MCP server.
type Transport interface {
	Call(ctx context.Context, id int64, method string, params any) (json.RawMessage, error)
	Notify(ctx context.Context, method string, params any) error
	SetProtocolVersion(version string)
	Close() error
}

// Client speaks MCP (initialize, tools/list, tools/call) over a Transport.
type Client struct {
	transport Transport
	redactor  *Redactor
	nextID    atomic.Int64
	maxPages  int
}

// NewClient wraps a Transport in an MCP Client.
func NewClient(tr Transport, redactor *Redactor) *Client {
	return &Client{
		transport: tr,
		redactor:  redactor,
		maxPages:  MaxToolPages,
	}
}

// Close releases the underlying transport.
func (c *Client) Close() error {
	if c == nil || c.transport == nil {
		return nil
	}
	return c.transport.Close()
}

// Initialize performs the MCP initialize handshake and sends notifications/initialized.
func (c *Client) Initialize(ctx context.Context) (*InitializeResult, error) {
	id := c.nextID.Add(1)
	raw, err := c.transport.Call(ctx, id, "initialize", InitializeParams{
		ProtocolVersion: ProtocolVersion,
		Capabilities:    map[string]any{},
		ClientInfo: ClientInfo{
			Name:    ClientName,
			Version: ClientVersion,
		},
	})
	if err != nil {
		return nil, err
	}
	var res InitializeResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, &TransportError{Msg: fmt.Sprintf("malformed initialize result: %v", err)}
	}
	if res.ProtocolVersion != "" {
		c.transport.SetProtocolVersion(res.ProtocolVersion)
	} else {
		c.transport.SetProtocolVersion(ProtocolVersion)
	}
	if err := c.transport.Notify(ctx, "notifications/initialized", map[string]any{}); err != nil {
		return nil, err
	}
	return &res, nil
}

// ListTools fetches all tools from the server, following nextCursor pagination.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	var all []Tool
	cursor := ""
	seenCursors := map[string]bool{}
	maxPages := c.maxPages
	if maxPages <= 0 {
		maxPages = MaxToolPages
	}
	for page := 0; page < maxPages; page++ {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		} else {
			params = map[string]any{}
		}
		id := c.nextID.Add(1)
		raw, err := c.transport.Call(ctx, id, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var res ToolsListResult
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, &TransportError{Msg: fmt.Sprintf("malformed tools/list result: %v", err)}
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" {
			return all, nil
		}
		if seenCursors[res.NextCursor] {
			return nil, &TransportError{Msg: "tools/list pagination loop detected (duplicate cursor)"}
		}
		seenCursors[res.NextCursor] = true
		cursor = res.NextCursor
	}
	return nil, &TransportError{Msg: fmt.Sprintf("tools/list exceeded maximum page limit (%d)", maxPages)}
}

// CallTool invokes a single MCP tool with already-validated arguments.
func (c *Client) CallTool(ctx context.Context, name string, arguments map[string]any) (*CallToolResult, error) {
	if arguments == nil {
		arguments = map[string]any{}
	}
	id := c.nextID.Add(1)
	raw, err := c.transport.Call(ctx, id, "tools/call", map[string]any{
		"name":      name,
		"arguments": arguments,
	})
	if err != nil {
		return nil, err
	}
	var res CallToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, &TransportError{Msg: fmt.Sprintf("malformed tools/call result: %v", err)}
	}
	return &res, nil
}

// idMatches checks whether a JSON-RPC response id matches the expected integer id.
func idMatches(raw json.RawMessage, want int64) bool {
	if len(raw) == 0 {
		return false
	}
	var got int64
	if err := json.Unmarshal(raw, &got); err == nil {
		return got == want
	}
	return false
}

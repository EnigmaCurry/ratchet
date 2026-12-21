package sshclient

// Pure-Go RFC 6455 WebSocket client (no external dependencies, no x/net).
//
// It performs the HTTP/1.1 Upgrade handshake over a plain TCP or TLS connection,
// frames client payloads with a crypto/rand 4-byte mask, reassembles fragmented
// messages, auto-replies masked pong to ping, and returns a structured
// *HTTPError for any non-101 response so ssh-proxy can inspect 423 Locked JSON.

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA

	// WriteChunkSize is the max payload of a single binary frame when streaming
	// stdin to the Pod (well within Ratchet's 512 KiB server-side frame limit).
	WriteChunkSize = 32 * 1024

	maxFramePayload = 8 * 1024 * 1024 // defensive cap on a single incoming frame
)

// HTTPError is returned by Dial when the server responds with a non-101 status.
// The full body is captured so callers can parse structured errors such as the
// 423 `{code:"pod_locked", pod_id, slug, unlock_url}` payload.
type HTTPError struct {
	StatusCode int
	Status     string
	Body       []byte
}

func (e *HTTPError) Error() string {
	var payload struct {
		Error string `json:"error"`
	}
	if len(e.Body) > 0 && json.Unmarshal(e.Body, &payload) == nil {
		if msg := strings.TrimSpace(payload.Error); msg != "" {
			return fmt.Sprintf("websocket: server returned HTTP %d %s: %s", e.StatusCode, e.Status, msg)
		}
	}
	return fmt.Sprintf("websocket: server returned HTTP %d %s", e.StatusCode, e.Status)
}

// PodLocked is the structured body of a 423 Locked response.
type PodLocked struct {
	Code      string `json:"code"`
	PodID     string `json:"pod_id"`
	Slug      string `json:"slug"`
	UnlockURL string `json:"unlock_url"`
}

// PodLockedInfo returns the parsed 423 pod_locked payload, if any.
func (e *HTTPError) PodLockedInfo() (*PodLocked, bool) {
	if e == nil || e.StatusCode != http.StatusLocked {
		return nil, false
	}
	return parsePodLocked(e.Body)
}

func parsePodLocked(body []byte) (*PodLocked, bool) {
	var p PodLocked
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, false
	}
	if p.Code != "pod_locked" {
		return nil, false
	}
	return &p, true
}

// Conn is a WebSocket connection. A single reader goroutine plus a mutex-guarded
// writer make the connection safe for one writer and one reader concurrently
// (the bidirectional ssh-proxy bridge).
type Conn struct {
	conn net.Conn
	br   *bufio.Reader
	bw   *bufio.Writer

	writeMu sync.Mutex

	// reassembly state for fragmented messages
	fragOpcode byte
	fragBuf    []byte
}

// WSURL converts an http(s) URL to the equivalent ws(s) URL, applying default
// ports (443 for wss, 80 for ws) when the original URL omitted a port.
func WSURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("websocket: parse url: %w", err)
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "wss", "ws":
		// already a websocket scheme
	default:
		return "", fmt.Errorf("websocket: unsupported scheme %q (want http/https/ws/wss)", u.Scheme)
	}
	if u.Port() == "" {
		if u.Scheme == "wss" {
			u.Host = net.JoinHostPort(u.Hostname(), "443")
		} else {
			u.Host = net.JoinHostPort(u.Hostname(), "80")
		}
	}
	return u.String(), nil
}

// Dial performs the WebSocket upgrade handshake. authHeader, when non-empty, is
// sent as the Authorization header (e.g. "Bearer <client_id>.<client_secret>").
func Dial(ctx context.Context, rawURL, authHeader string) (*Conn, error) {
	wsURL, err := WSURL(rawURL)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(wsURL)
	if err != nil {
		return nil, fmt.Errorf("websocket: parse ws url: %w", err)
	}

	d := net.Dialer{Timeout: 15 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, fmt.Errorf("websocket: dial %s: %w", u.Host, err)
	}

	if u.Scheme == "wss" {
		tlsConn := tls.Client(conn, &tls.Config{
			ServerName: u.Hostname(),
			MinVersion: tls.VersionTLS12,
		})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, fmt.Errorf("websocket: tls handshake: %w", err)
		}
		conn = tlsConn
	}

	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		conn.Close()
		return nil, fmt.Errorf("websocket: rand: %w", err)
	}
	secKey := base64.StdEncoding.EncodeToString(key)

	req := &http.Request{
		Method:     "GET",
		URL:        &url.URL{Scheme: "http", Host: u.Host, Path: u.Path, RawQuery: u.RawQuery},
		Host:       u.Host,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     make(http.Header),
	}
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", secKey)
	req.Header.Set("Sec-WebSocket-Version", "13")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}

	br := bufio.NewReader(conn)
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, fmt.Errorf("websocket: write upgrade request: %w", err)
	}

	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("websocket: read upgrade response: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		conn.Close()
		return nil, &HTTPError{StatusCode: resp.StatusCode, Status: resp.Status, Body: body}
	}

	gotAccept := resp.Header.Get("Sec-WebSocket-Accept")
	wantAccept := expectedAccept(secKey)
	if gotAccept != wantAccept {
		conn.Close()
		return nil, fmt.Errorf("websocket: bad Sec-WebSocket-Accept (got %q, want %q)", gotAccept, wantAccept)
	}

	return &Conn{
		conn: conn,
		br:   br,
		bw:   bufio.NewWriterSize(conn, WriteChunkSize*2),
	}, nil
}

func expectedAccept(secKey string) string {
	h := sha1.New()
	h.Write([]byte(secKey))
	h.Write([]byte(wsGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// Close sends a close frame and closes the underlying connection.
func (c *Conn) Close() error {
	_ = c.writeFrame(opClose, nil)
	return c.conn.Close()
}

// CloseFrame sends a close frame without closing the underlying connection
// (a "shutdown write" used for clean bidirectional teardown).
func (c *Conn) CloseFrame() error {
	return c.writeFrame(opClose, nil)
}

// WriteBinary sends payload as a single complete binary message.
func (c *Conn) WriteBinary(payload []byte) error {
	return c.writeFrame(opBinary, payload)
}

// WriteBinaryChunked streams payload as one or more binary messages of at most
// chunkSize bytes each (used for 32 KiB stdin chunking).
func (c *Conn) WriteBinaryChunked(payload []byte, chunkSize int) error {
	if chunkSize <= 0 {
		chunkSize = WriteChunkSize
	}
	for len(payload) > 0 {
		n := chunkSize
		if n > len(payload) {
			n = len(payload)
		}
		if err := c.writeFrame(opBinary, payload[:n]); err != nil {
			return err
		}
		payload = payload[n:]
	}
	return nil
}

// ReadMessage returns the next complete data message, transparently reassembling
// fragmented messages, replying pong to ping, and converting close into io.EOF.
func (c *Conn) ReadMessage() (opcode byte, data []byte, err error) {
	for {
		fin, op, payload, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}

		switch op {
		case opPing:
			if err := c.writeFrame(opPong, payload); err != nil {
				return 0, nil, err
			}
			continue
		case opPong:
			continue
		case opClose:
			_ = c.writeFrame(opClose, payload)
			return 0, nil, io.EOF
		case opText, opBinary:
			if fin {
				return op, payload, nil
			}
			c.fragOpcode = op
			c.fragBuf = append(c.fragBuf[:0], payload...)
			continue
		case opContinuation:
			if c.fragOpcode == 0 {
				return 0, nil, errors.New("websocket: continuation frame without start")
			}
			c.fragBuf = append(c.fragBuf, payload...)
			if len(c.fragBuf) > maxFramePayload {
				return 0, nil, errors.New("websocket: fragmented message too large")
			}
			if fin {
				op := c.fragOpcode
				data := c.fragBuf
				c.fragOpcode = 0
				c.fragBuf = nil
				return op, data, nil
			}
			continue
		default:
			return 0, nil, fmt.Errorf("websocket: unexpected opcode 0x%x", op)
		}
	}
}

func (c *Conn) readFrame() (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = hdr[0]&0x80 != 0
	opcode = hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7f)

	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > maxFramePayload {
		return false, 0, nil, errors.New("websocket: frame too large")
	}

	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}

	payload = make([]byte, int(length))
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return false, 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= maskKey[i&3]
		}
	}
	return fin, opcode, payload, nil
}

func (c *Conn) writeFrame(opcode byte, payload []byte) error {
	if len(payload) > maxFramePayload {
		return errors.New("websocket: frame payload too large")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	var hdr []byte
	hdr = append(hdr, 0x80|opcode) // FIN + opcode; masking bit is always set for clients
	switch {
	case len(payload) < 126:
		hdr = append(hdr, 0x80|byte(len(payload)))
	case len(payload) <= 0xFFFF:
		hdr = append(hdr, 0x80|126)
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(len(payload)))
		hdr = append(hdr, ext[:]...)
	default:
		hdr = append(hdr, 0x80|127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(len(payload)))
		hdr = append(hdr, ext[:]...)
	}

	var maskKey [4]byte
	if _, err := rand.Read(maskKey[:]); err != nil {
		return err
	}
	hdr = append(hdr, maskKey[:]...)

	if _, err := c.bw.Write(hdr); err != nil {
		return err
	}
	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ maskKey[i&3]
	}
	if _, err := c.bw.Write(masked); err != nil {
		return err
	}
	return c.bw.Flush()
}

// LocalAddr returns the local address of the underlying connection (test helper).
func (c *Conn) LocalAddr() net.Addr { return c.conn.LocalAddr() }

// RemoteAddr returns the remote address of the underlying connection (test helper).
func (c *Conn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }

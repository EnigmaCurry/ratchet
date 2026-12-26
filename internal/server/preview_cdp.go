package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

const (
	cdpDefaultViewportWidth  = 1280
	cdpDefaultViewportHeight = 800
	cdpMinViewportDim        = 200
	cdpMaxViewportDim        = 3840
	cdpMaxScreencastDim      = 4096
	cdpDefaultIdleGrace      = 60 * time.Second
	cdpMaxFramePayload       = 32 * 1024 * 1024 // 32 MiB for full-page base64 PNG screenshots
	cdpRPCTimeout            = 25 * time.Second
	cdpScreencastQuality     = 92
	cdpViewerWriteDeadline   = 10 * time.Second
	cdpViewerCloseDeadline   = 1 * time.Second
	cdpAsyncQueueSize        = 1024
	cdpMaxWaitMS             = 5000
	cdpMaxEvalJSBytes        = 16 * 1024
	cdpDefaultEvalTimeout    = 5 * time.Second
	cdpMaxEvalResultBytes    = 8 * 1024
	cdpMaxEvalResultRunes    = 8000
	cdpEvalTruncSuffix       = "…(truncated)"
	cdpMaxEvalErrorRunes     = 2000
	cdpMaxConsoleErrors      = 25
	cdpMaxConsoleErrorRunes  = 500
)

var errCDPClosed = errors.New("preview cdp: connection closed")

// previewCDPSandbox is the slice of SandboxManager needed by Live Chrome CDP
// preview and exact-state screenshot capture. *sandbox.SandboxManager implements it.
type previewCDPSandbox interface {
	EnsurePodCDP(ctx context.Context, pod model.Pod, wake bool) (int, error)
	StopPodCDP(ctx context.Context, pod model.Pod) error
	DialPodPort(ctx context.Context, pod model.Pod, port int) (net.Conn, error)
	WriteWorkspaceFile(ctx context.Context, pod model.Pod, path string, src io.Reader) (int64, error)
}

// cdpViewportState represents the active viewport emulation state of a Pod's
// shared live CDP session.
type cdpViewportState struct {
	Mode   string  `json:"mode"`   // "responsive" | "fixed"
	Width  int     `json:"width"`  // 200..3840
	Height int     `json:"height"` // 200..3840
	DPR    float64 `json:"dpr"`    // 0.5..4.0
	Mobile bool    `json:"mobile"`
}

func defaultCDPViewport() cdpViewportState {
	return cdpViewportState{
		Mode:   "responsive",
		Width:  cdpDefaultViewportWidth,
		Height: cdpDefaultViewportHeight,
		DPR:    1,
		Mobile: false,
	}
}

func clampViewportDim(v, def int) int {
	if v <= 0 {
		return def
	}
	if v < cdpMinViewportDim {
		return cdpMinViewportDim
	}
	if v > cdpMaxViewportDim {
		return cdpMaxViewportDim
	}
	return v
}

func clampViewportDPR(dpr float64) float64 {
	if math.IsNaN(dpr) || math.IsInf(dpr, 0) || dpr <= 0 {
		return 1
	}
	if dpr < 0.5 {
		return 0.5
	}
	if dpr > 4 {
		return 4
	}
	return dpr
}

func clampScreencastDim(v int) int {
	if v < cdpMinViewportDim {
		return cdpMinViewportDim
	}
	if v > cdpMaxScreencastDim {
		return cdpMaxScreencastDim
	}
	return v
}

func screencastPhysicalDims(vp cdpViewportState) (int, int) {
	w := clampViewportDim(vp.Width, cdpDefaultViewportWidth)
	h := clampViewportDim(vp.Height, cdpDefaultViewportHeight)
	dpr := clampViewportDPR(vp.DPR)
	maxW := clampScreencastDim(int(math.Round(float64(w) * dpr)))
	maxH := clampScreencastDim(int(math.Round(float64(h) * dpr)))
	return maxW, maxH
}

func isReservedCDPPort(port, cdpPort int) bool {
	if port == sandbox.DefaultPodCDPPort {
		return true
	}
	return cdpPort > 0 && port == cdpPort
}

// buildLoopbackPreviewURL validates port and path for Pod-local loopback
// navigation, rejecting non-loopback URLs, relative/authority paths, reserved
// preview routes, and Chromium's own internal CDP port.
func buildLoopbackPreviewURL(port int, path string, cdpPort int) (cleanPath string, fullURL string, err error) {
	if port < 1 || port > 65535 {
		return "", "", errors.New("port must be between 1 and 65535")
	}
	if isReservedCDPPort(port, cdpPort) {
		return "", "", errors.New("port cannot target the internal CDP debugging endpoint")
	}
	if path == "" {
		path = "/"
	}
	if len(path) > previewBookmarkMaxPathLen {
		return "", "", errors.New("path is too long")
	}
	if !validPreviewPath(path) || strings.HasPrefix(path, previewReservedPrefix) {
		return "", "", errors.New("path must be an absolute path on the preview host")
	}
	return path, "http://127.0.0.1:" + strconv.Itoa(port) + path, nil
}

// parseLoopbackFrameURL extracts the effective loopback port (defaulting empty
// HTTP port to 80) and full path (including query and #fragment) from an
// in-page loopback HTTP URL.
func parseLoopbackFrameURL(rawURL string) (port int, fullPath string, ok bool) {
	if rawURL == "" || rawURL == "about:blank" {
		return 0, "", false
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "http" {
		return 0, "", false
	}
	port = 80
	if ps := u.Port(); ps != "" {
		p, perr := strconv.Atoi(ps)
		if perr != nil || p < 1 || p > 65535 {
			return 0, "", false
		}
		port = p
	}
	fullPath = u.EscapedPath()
	if fullPath == "" {
		fullPath = "/"
	}
	if u.RawQuery != "" {
		fullPath += "?" + u.RawQuery
	}
	if u.Fragment != "" {
		fullPath += "#" + u.EscapedFragment()
	} else if strings.HasSuffix(rawURL, "#") {
		fullPath += "#"
	}
	return port, fullPath, true
}

// canonicalLoopbackNavKey extracts the canonical loopback (port, pathWithoutFragment)
// for matching a pending loopback navigation URL against Chromium's
// Page.frameNavigated frame.url (which omits default :80 and splits #fragment
// into frame.urlFragment).
func canonicalLoopbackNavKey(rawURL string) (port int, pathNoFrag string, ok bool) {
	if rawURL == "" || rawURL == "about:blank" {
		return 0, "", false
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "http" || u.User != nil {
		return 0, "", false
	}
	switch strings.ToLower(strings.TrimSuffix(u.Hostname(), ".")) {
	case "127.0.0.1", "localhost", "::1":
	default:
		return 0, "", false
	}
	port, fullPath, ok := parseLoopbackFrameURL(rawURL)
	if !ok {
		return 0, "", false
	}
	if i := strings.IndexByte(fullPath, '#'); i >= 0 {
		fullPath = fullPath[:i]
	}
	return port, fullPath, true
}

func pendingNavURLMatches(pendingURL, frameURL string) bool {
	if pendingURL == "" || frameURL == "" {
		return false
	}
	if pendingURL == frameURL {
		return true
	}
	pPort, pPath, pOK := canonicalLoopbackNavKey(pendingURL)
	fPort, fPath, fOK := canonicalLoopbackNavKey(frameURL)
	return pOK && fOK && pPort == fPort && pPath == fPath
}

// isAllowedCDPTopNavigationURL checks whether a top-level browser frame URL is
// permitted inside the Pod's headless Chromium session.
func isAllowedCDPTopNavigationURL(rawURL string, cdpPort int) bool {
	if rawURL == "about:blank" {
		return true
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.User != nil {
		return false
	}
	if u.Scheme != "http" {
		return false
	}
	switch strings.ToLower(strings.TrimSuffix(u.Hostname(), ".")) {
	case "127.0.0.1", "localhost", "::1":
	default:
		return false
	}
	portStr := u.Port()
	if portStr == "" {
		portStr = "80"
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1 || p > 65535 {
		return false
	}
	return !isReservedCDPPort(p, cdpPort)
}

func isBlockedNonPublicIP(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return true
	}
	if len(ip) == net.IPv4len {
		// 0.0.0.0/8, 100.64.0.0/10 (CGNAT / Alibaba metadata 100.100.100.200),
		// 198.18.0.0/15, and 240.0.0.0/4 reserved space.
		if ip[0] == 0 {
			return true
		}
		if ip[0] == 100 && (ip[1]&0xc0) == 64 {
			return true
		}
		if ip[0] == 198 && (ip[1] == 18 || ip[1] == 19) {
			return true
		}
		if ip[0] >= 240 {
			return true
		}
	}
	return false
}

// isAllowedCDPSubresourceURL checks whether an in-page subresource or child
// <iframe> subframe request is permitted. Top-level frame navigation remains
// strictly loopback-only via isAllowedCDPTopNavigationURL, while subresources
// and child subframes may load about:srcdoc, data:, loopback blob:, loopback
// http/ws, and public https:// assets (Google Fonts, Tailwind/unpkg/jsdelivr
// CDNs), blocking file://, chrome://, cdpPort on any host, cloud metadata,
// link-local, and RFC1918/ULA private addresses.
func isAllowedCDPSubresourceURL(rawURL string, cdpPort int) bool {
	switch rawURL {
	case "about:blank", "about:srcdoc":
		return true
	}
	lower := strings.ToLower(rawURL)
	if strings.HasPrefix(lower, "data:") {
		return true
	}
	if strings.HasPrefix(lower, "blob:") {
		inner := rawURL[len("blob:"):]
		return isAllowedCDPTopNavigationURL(inner, cdpPort)
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "http", "https", "ws", "wss":
	default:
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return false
	}
	portStr := u.Port()
	if portStr == "" {
		switch u.Scheme {
		case "https", "wss":
			portStr = "443"
		default:
			portStr = "80"
		}
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1 || p > 65535 {
		return false
	}
	if isReservedCDPPort(p, cdpPort) {
		return false
	}

	switch host {
	case "127.0.0.1", "localhost", "::1":
		return true
	}

	// Non-loopback subresources are restricted strictly to HTTPS on public hosts.
	if u.Scheme != "https" {
		return false
	}
	if host == "metadata.google.internal" || host == "metadata" || host == "instance-data" ||
		strings.HasSuffix(host, ".internal") || strings.HasSuffix(host, ".localhost") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedNonPublicIP(ip) {
			return false
		}
	}
	return true
}

// validateScreenshotOutputPath validates a custom screenshot output path so it
// is strictly inside /workspace, never traverses '..', never touches
// /workspace/.ratchet, and ends with .png.
func validateScreenshotOutputPath(rawPath string) (string, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", errors.New("output_path must not be empty")
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return "", errors.New("output_path contains invalid characters")
		}
	}
	if !strings.HasPrefix(p, "/") {
		return "", errors.New("output_path must be an absolute path inside /workspace")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", errors.New("output_path must not contain '..'")
		}
	}
	clean := filepath.Clean(p)
	if !strings.HasPrefix(clean, "/workspace/") {
		return "", errors.New("output_path must be inside /workspace")
	}
	if clean == "/workspace/.ratchet" || strings.HasPrefix(clean, "/workspace/.ratchet/") {
		return "", errors.New("output_path cannot target /workspace/.ratchet")
	}
	if !strings.EqualFold(filepath.Ext(clean), ".png") || strings.EqualFold(filepath.Base(clean), ".png") {
		return "", errors.New("output_path must have a .png filename")
	}
	return clean, nil
}

func defaultScreenshotOutputPath(port, width, height int, now time.Time) string {
	return fmt.Sprintf("/workspace/screenshots/%d-%dx%d-%s.png",
		port, width, height, now.UTC().Format("20060102-150405"))
}

// pngDimensions extracts pixel width and height from a PNG IHDR chunk when
// present, returning (0, 0) if data does not start with a standard PNG header.
func pngDimensions(data []byte) (int, int) {
	const pngSig = "\x89PNG\r\n\x1a\n"
	if len(data) < 24 || string(data[:8]) != pngSig || string(data[12:16]) != "IHDR" {
		return 0, 0
	}
	w := int(binary.BigEndian.Uint32(data[16:20]))
	h := int(binary.BigEndian.Uint32(data[20:24]))
	if w <= 0 || h <= 0 {
		return 0, 0
	}
	return w, h
}

// ---------------------------------------------------------------------------
// Minimal RFC 6455 CDP WebSocket JSON-RPC client over net.Conn
// ---------------------------------------------------------------------------

type cdpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *cdpRPCError) Error() string {
	return fmt.Sprintf("cdp error %d: %s", e.Code, e.Message)
}

type cdpRPCResponse struct {
	Result json.RawMessage
	Error  *cdpRPCError
}

type cdpAsyncCmd struct {
	method string
	params any
}

type cdpConn struct {
	conn net.Conn
	br   *bufio.Reader
	bw   *bufio.Writer

	writeMu sync.Mutex
	nextID  atomic.Int64

	mu       sync.Mutex
	pending  map[int64]chan cdpRPCResponse
	isClosed bool
	closed   chan struct{}

	asyncCh chan cdpAsyncCmd
	onEvent func(method string, params json.RawMessage)
	onClose func()
}

func dialCDPWebSocket(ctx context.Context, sb previewCDPSandbox, pod model.Pod, cdpPort int, wsPath string, onEvent func(string, json.RawMessage), onClose func()) (*cdpConn, error) {
	rawConn, err := sb.DialPodPort(ctx, pod, cdpPort)
	if err != nil {
		return nil, err
	}

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	secKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	hostHeader := "127.0.0.1:" + strconv.Itoa(cdpPort)
	if wsPath == "" {
		wsPath = "/"
	}
	req := &http.Request{
		Method:     http.MethodGet,
		URL:        &url.URL{Scheme: "http", Host: hostHeader, Path: wsPath},
		Host:       hostHeader,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     make(http.Header),
	}
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", secKey)
	req.Header.Set("Sec-WebSocket-Version", "13")

	type hsResult struct {
		br  *bufio.Reader
		err error
	}
	hsDone := make(chan hsResult, 1)
	go func() {
		br := bufio.NewReaderSize(rawConn, 64*1024)
		if werr := req.Write(rawConn); werr != nil {
			hsDone <- hsResult{err: fmt.Errorf("cdp ws write upgrade: %w", werr)}
			return
		}
		resp, rerr := http.ReadResponse(br, req)
		if rerr != nil {
			hsDone <- hsResult{err: fmt.Errorf("cdp ws read upgrade: %w", rerr)}
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusSwitchingProtocols {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			hsDone <- hsResult{err: fmt.Errorf("cdp ws upgrade HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))}
			return
		}
		sum := sha1.Sum([]byte(secKey + wsGUID))
		wantAccept := base64.StdEncoding.EncodeToString(sum[:])
		if resp.Header.Get("Sec-WebSocket-Accept") != wantAccept {
			hsDone <- hsResult{err: errors.New("cdp ws: invalid Sec-WebSocket-Accept")}
			return
		}
		hsDone <- hsResult{br: br}
	}()

	var br *bufio.Reader
	select {
	case res := <-hsDone:
		if res.err != nil {
			_ = rawConn.Close()
			return nil, res.err
		}
		br = res.br
	case <-ctx.Done():
		_ = rawConn.Close()
		return nil, ctx.Err()
	}

	c := &cdpConn{
		conn:    rawConn,
		br:      br,
		bw:      bufio.NewWriterSize(rawConn, 32*1024),
		pending: make(map[int64]chan cdpRPCResponse),
		closed:  make(chan struct{}),
		asyncCh: make(chan cdpAsyncCmd, cdpAsyncQueueSize),
		onEvent: onEvent,
		onClose: onClose,
	}
	go c.asyncLoop()
	go c.readLoop()
	return c, nil
}

func (c *cdpConn) close() {
	c.mu.Lock()
	if c.isClosed {
		c.mu.Unlock()
		return
	}
	c.isClosed = true
	close(c.closed)
	c.pending = make(map[int64]chan cdpRPCResponse)
	c.mu.Unlock()

	_ = c.conn.Close()
	if c.onClose != nil {
		c.onClose()
	}
}

func (c *cdpConn) sendAsync(method string, params any) {
	select {
	case <-c.closed:
		return
	default:
	}
	select {
	case c.asyncCh <- cdpAsyncCmd{method: method, params: params}:
	default:
		// Never spawn unbounded goroutines when the async buffer fills.
		// High-rate mouseMoved events can be dropped safely; a stalled CDP
		// socket that cannot drain protocol ACKs fails closed.
		if method == "Input.dispatchMouseEvent" {
			return
		}
		c.close()
	}
}

func (c *cdpConn) asyncLoop() {
	for {
		select {
		case <-c.closed:
			return
		case cmd := <-c.asyncCh:
			if err := c.writeCommand(c.nextID.Add(1), cmd.method, cmd.params); err != nil {
				c.close()
				return
			}
		}
	}
}

func (c *cdpConn) call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	respCh := make(chan cdpRPCResponse, 1)

	c.mu.Lock()
	if c.isClosed {
		c.mu.Unlock()
		return errCDPClosed
	}
	c.pending[id] = respCh
	c.mu.Unlock()

	if err := c.writeCommand(id, method, params); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		c.close()
		return err
	}

	callCtx, cancel := context.WithTimeout(ctx, cdpRPCTimeout)
	defer cancel()

	select {
	case resp := <-respCh:
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	case <-c.closed:
		return errCDPClosed
	case <-callCtx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return callCtx.Err()
	}
}

func (c *cdpConn) writeCommand(id int64, method string, params any) error {
	payload, err := json.Marshal(struct {
		ID     int64  `json:"id"`
		Method string `json:"method"`
		Params any    `json:"params,omitempty"`
	}{
		ID:     id,
		Method: method,
		Params: params,
	})
	if err != nil {
		return err
	}
	return c.writeMaskedFrame(0x1, payload)
}

func (c *cdpConn) writeMaskedFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0f)
	n := 2
	switch {
	case len(payload) < 126:
		hdr[1] = 0x80 | byte(len(payload))
	case len(payload) <= 0xffff:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(len(payload)))
		n = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(len(payload)))
		n = 10
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	copy(hdr[n:n+4], mask[:])
	n += 4

	if _, err := c.bw.Write(hdr[:n]); err != nil {
		return err
	}
	if len(payload) > 0 {
		masked := make([]byte, len(payload))
		for i, b := range payload {
			masked[i] = b ^ mask[i&3]
		}
		if _, err := c.bw.Write(masked); err != nil {
			return err
		}
	}
	return c.bw.Flush()
}

func (c *cdpConn) readLoop() {
	defer c.close()
	var fragOp byte
	var fragBuf []byte

	for {
		fin, op, payload, err := c.readFrame()
		if err != nil {
			return
		}
		switch op {
		case 0x8: // close
			return
		case 0x9: // ping
			_ = c.writeMaskedFrame(0xA, payload)
			continue
		case 0xA: // pong
			continue
		case 0x1, 0x2:
			if fin {
				c.dispatchMessage(payload)
				continue
			}
			fragOp = op
			fragBuf = append(fragBuf[:0], payload...)
		case 0x0:
			if fragOp == 0 {
				return
			}
			if len(fragBuf)+len(payload) > cdpMaxFramePayload {
				return
			}
			fragBuf = append(fragBuf, payload...)
			if fin {
				msg := make([]byte, len(fragBuf))
				copy(msg, fragBuf)
				fragOp = 0
				fragBuf = fragBuf[:0]
				c.dispatchMessage(msg)
			}
		default:
			return
		}
	}
}

func (c *cdpConn) readFrame() (fin bool, opcode byte, payload []byte, err error) {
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
	if length > cdpMaxFramePayload {
		return false, 0, nil, fmt.Errorf("cdp ws: frame exceeds %d bytes", cdpMaxFramePayload)
	}

	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload = make([]byte, int(length))
	if length > 0 {
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i&3]
			}
		}
	}
	return fin, opcode, payload, nil
}

func (c *cdpConn) dispatchMessage(raw []byte) {
	var env struct {
		ID     *int64          `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  *cdpRPCError    `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return
	}
	if env.ID != nil {
		c.mu.Lock()
		ch, ok := c.pending[*env.ID]
		if ok {
			delete(c.pending, *env.ID)
		}
		c.mu.Unlock()
		if ok {
			ch <- cdpRPCResponse{Result: env.Result, Error: env.Error}
		}
		return
	}
	if env.Method != "" && c.onEvent != nil {
		c.onEvent(env.Method, env.Params)
	}
}

// discoverOrCreateCDPPageTarget queries http://127.0.0.1:<cdpPort>/json/list
// over DialPodPort and returns the target ID and WebSocket debugger path for
// the shared page target (creating one via /json/new?about:blank if none exists).
func discoverOrCreateCDPPageTarget(ctx context.Context, sb previewCDPSandbox, pod model.Pod, cdpPort int) (targetID string, wsPath string, err error) {
	type cdpTarget struct {
		ID                   string `json:"id"`
		Type                 string `json:"type"`
		URL                  string `json:"url"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}

	doHTTP := func(method, reqPath string) (int, []byte, error) {
		conn, err := sb.DialPodPort(ctx, pod, cdpPort)
		if err != nil {
			return 0, nil, err
		}
		defer conn.Close()

		hostHeader := "127.0.0.1:" + strconv.Itoa(cdpPort)
		req, err := http.NewRequestWithContext(ctx, method, "http://"+hostHeader+reqPath, nil)
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Connection", "close")
		if err := req.Write(conn); err != nil {
			return 0, nil, err
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		return resp.StatusCode, body, err
	}

	extractTarget := func(id, rawWS string) (string, string, error) {
		u, err := url.Parse(strings.TrimSpace(rawWS))
		if err != nil || u.Path == "" {
			return "", "", fmt.Errorf("invalid cdp webSocketDebuggerUrl %q", rawWS)
		}
		p := u.Path
		if id == "" {
			if idx := strings.LastIndexByte(p, '/'); idx >= 0 && idx+1 < len(p) {
				id = p[idx+1:]
			}
		}
		if u.RawQuery != "" {
			p += "?" + u.RawQuery
		}
		return id, p, nil
	}

	code, body, err := doHTTP(http.MethodGet, "/json/list")
	if err != nil {
		return "", "", err
	}
	if code == http.StatusOK {
		var list []cdpTarget
		if err := json.Unmarshal(body, &list); err == nil {
			for _, t := range list {
				if t.Type == "page" && t.WebSocketDebuggerURL != "" {
					return extractTarget(t.ID, t.WebSocketDebuggerURL)
				}
			}
		}
	}

	// No page target exists yet: create one via PUT /json/new?about:blank
	// (falling back to GET for older Chromium builds).
	for _, method := range []string{http.MethodPut, http.MethodGet} {
		ncode, nbody, nerr := doHTTP(method, "/json/new?about:blank")
		if nerr != nil {
			continue
		}
		if ncode == http.StatusOK {
			var created cdpTarget
			if json.Unmarshal(nbody, &created) == nil && created.WebSocketDebuggerURL != "" {
				return extractTarget(created.ID, created.WebSocketDebuggerURL)
			}
		}
	}
	return "", "", errors.New("preview cdp: could not locate or create a page target")
}

// ---------------------------------------------------------------------------
// Shared per-Pod Live CDP Preview Manager
// ---------------------------------------------------------------------------

type cdpStatusMsg struct {
	Type     string           `json:"type"`   // "status"
	Status   string           `json:"status"` // "connecting" | "live" | "stopped" | "locked" | "error"
	Port     int              `json:"port,omitempty"`
	Path     string           `json:"path,omitempty"`
	URL      string           `json:"url,omitempty"`
	Viewport cdpViewportState `json:"viewport"`
	Error    string           `json:"error,omitempty"`
	Code     string           `json:"code,omitempty"` // "pod_asleep" says why it stopped; the page does not go by Error
}

type cdpFrameMsg struct {
	Type      string  `json:"type"` // "frame"
	Data      string  `json:"data"`
	Width     int     `json:"width"`
	Height    int     `json:"height"`
	DPR       float64 `json:"dpr,omitempty"`
	SessionID int     `json:"session_id,omitempty"`
}

type cdpScreenshotSavedMsg struct {
	Type   string `json:"type"` // "screenshot_saved"
	Path   string `json:"path"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Bytes  int64  `json:"bytes"`
}

type cdpViewer struct {
	ws            *wsConn
	userID        string
	authSessionID string
	ctrlCh        chan any
	frameCh       chan cdpFrameMsg // 1-slot conflated queue so slow clients never wedge the server
	done          chan struct{}
	closeOnce     sync.Once
}

func newCDPViewer(ws *wsConn, userID, authSessionID string) *cdpViewer {
	return &cdpViewer{
		ws:            ws,
		userID:        userID,
		authSessionID: authSessionID,
		ctrlCh:        make(chan any, 32),
		frameCh:       make(chan cdpFrameMsg, 1),
		done:          make(chan struct{}),
	}
}

func (v *cdpViewer) enqueueControl(msg any) {
	select {
	case <-v.done:
		return
	default:
	}
	select {
	case v.ctrlCh <- msg:
	default:
	}
}

func (v *cdpViewer) enqueueFrame(msg cdpFrameMsg) {
	select {
	case <-v.done:
		return
	default:
	}
	select {
	case v.frameCh <- msg:
	default:
		// Conflate: drop the older unread frame so the client always receives
		// the freshest screencast frame without unbounded buffering or blocking.
		select {
		case <-v.frameCh:
		default:
		}
		select {
		case v.frameCh <- msg:
		default:
		}
	}
}

func (v *cdpViewer) closeWithStatus(status *cdpStatusMsg) {
	v.closeOnce.Do(func() {
		close(v.done)
		// Bound socket teardown to 1s; setting the write deadline also
		// immediately unblocks any stalled in-flight writerLoop write on wmu.
		_ = v.ws.SetWriteDeadline(time.Now().Add(cdpViewerCloseDeadline))
		if status != nil {
			_ = v.ws.WriteJSON(status)
		}
		_ = v.ws.CloseNormal("")
	})
}

func (v *cdpViewer) writerLoop() {
	writeTimed := func(msg any) error {
		_ = v.ws.SetWriteDeadline(time.Now().Add(cdpViewerWriteDeadline))
		return v.ws.WriteJSON(msg)
	}
	for {
		// Always drain priority control messages before frames.
		select {
		case <-v.done:
			return
		case ctrl := <-v.ctrlCh:
			if err := writeTimed(ctrl); err != nil {
				v.closeWithStatus(nil)
				return
			}
			continue
		default:
		}

		select {
		case <-v.done:
			return
		case ctrl := <-v.ctrlCh:
			if err := writeTimed(ctrl); err != nil {
				v.closeWithStatus(nil)
				return
			}
		case frame := <-v.frameCh:
			if err := writeTimed(frame); err != nil {
				v.closeWithStatus(nil)
				return
			}
		}
	}
}

// podCDPSession holds the single shared live CDP page session for one Pod.
// Strict global lock hierarchy: opMu -> podLifecycleGate -> mgr.mu -> sess.mu.
// sess.mu is a leaf lock and must NEVER acquire mgr.mu, podLifecycleGate, or opMu.
type podCDPSession struct {
	mgr   *previewCDPManager
	podID string

	opMu sync.Mutex

	mu                sync.Mutex
	pod               model.Pod
	ownerUserID       string
	lastAuthSessionID string
	ctx               context.Context
	cancel            context.CancelFunc
	closed            bool
	cdp               *cdpConn
	cdpPort           int
	targetID          string
	mainFrameID       string
	port              int
	path              string
	currentURL        string
	viewport          cdpViewportState
	screencasting     bool
	activeOps         int
	viewers           map[*cdpViewer]struct{}
	idleTimer         *time.Timer
	idleSeq           uint64
	consoleErrors     []string
	pendingNavURL     string
}

type previewCDPManager struct {
	s               *Server
	sandbox         previewCDPSandbox
	idleGraceNs     atomic.Int64
	sweepIntervalNs atomic.Int64
	evalTimeoutNs   atomic.Int64
	sweepWakeCh     chan struct{}

	nowMu sync.RWMutex
	nowFn func() time.Time

	mu       sync.Mutex
	sessions map[string]*podCDPSession
	podGates map[string]*sync.Mutex
	podPorts map[string]int
	sweeping bool
}

func newPreviewCDPManager(s *Server) *previewCDPManager {
	sb, _ := s.deps.Sandbox.(previewCDPSandbox)
	m := &previewCDPManager{
		s:           s,
		sandbox:     sb,
		sweepWakeCh: make(chan struct{}, 1),
		nowFn:       time.Now,
		sessions:    make(map[string]*podCDPSession),
		podGates:    make(map[string]*sync.Mutex),
		podPorts:    make(map[string]int),
	}
	m.idleGraceNs.Store(int64(cdpDefaultIdleGrace))
	m.sweepIntervalNs.Store(int64(previewSweepInterval))
	m.evalTimeoutNs.Store(int64(cdpDefaultEvalTimeout))
	return m
}

func (m *previewCDPManager) enabled() bool {
	return m != nil && m.sandbox != nil
}

func (m *previewCDPManager) now() time.Time {
	m.nowMu.RLock()
	fn := m.nowFn
	m.nowMu.RUnlock()
	if fn == nil {
		return time.Now()
	}
	return fn()
}

func (m *previewCDPManager) idleGrace() time.Duration {
	if d := time.Duration(m.idleGraceNs.Load()); d > 0 {
		return d
	}
	return cdpDefaultIdleGrace
}

func (m *previewCDPManager) sweepInterval() time.Duration {
	if d := time.Duration(m.sweepIntervalNs.Load()); d > 0 {
		return d
	}
	return previewSweepInterval
}

func (m *previewCDPManager) evalTimeout() time.Duration {
	if d := time.Duration(m.evalTimeoutNs.Load()); d > 0 {
		return d
	}
	return cdpDefaultEvalTimeout
}

// SetPreviewCDPEvalTimeout overrides the per-call Runtime.evaluate timeout
// used by DrivePodPreview (test hook).
func (s *Server) SetPreviewCDPEvalTimeout(d time.Duration) {
	if s.previewCDP != nil && d > 0 {
		s.previewCDP.evalTimeoutNs.Store(int64(d))
	}
}

// SetPreviewCDPIdleGrace overrides the idle grace timeout before an unattended
// Pod Chromium process is stopped (test hook).
func (s *Server) SetPreviewCDPIdleGrace(d time.Duration) {
	if s.previewCDP != nil {
		s.previewCDP.idleGraceNs.Store(int64(d))
	}
}

// SetPreviewCDPSweepInterval overrides the periodic login-session revalidation
// sweep interval on active CDP preview sessions (test hook).
func (s *Server) SetPreviewCDPSweepInterval(d time.Duration) {
	if s.previewCDP != nil {
		s.previewCDP.sweepIntervalNs.Store(int64(d))
		if s.previewCDP.sweepWakeCh != nil {
			select {
			case s.previewCDP.sweepWakeCh <- struct{}{}:
			default:
			}
		}
	}
}

// SetPreviewCDPClock overrides the clock used by CDP preview session expiry
// checks and default screenshot timestamps (test hook).
func (s *Server) SetPreviewCDPClock(now func() time.Time) {
	if s.previewCDP != nil && now != nil {
		s.previewCDP.nowMu.Lock()
		s.previewCDP.nowFn = now
		s.previewCDP.nowMu.Unlock()
	}
}

func (m *previewCDPManager) podLifecycleLock(podID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.podGates[podID]
	if !ok {
		g = &sync.Mutex{}
		m.podGates[podID] = g
	}
	return g
}

func (m *previewCDPManager) setPodCDPPort(podID string, port int) {
	m.mu.Lock()
	if port > 0 {
		m.podPorts[podID] = port
	} else {
		delete(m.podPorts, podID)
	}
	m.mu.Unlock()
}

func (m *previewCDPManager) activeCDPPort(podID string) int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	port := m.podPorts[podID]
	sess := m.sessions[podID]
	m.mu.Unlock()
	if sess != nil {
		sess.mu.Lock()
		if !sess.closed && sess.cdpPort > 0 {
			port = sess.cdpPort
		}
		sess.mu.Unlock()
	}
	return port
}

func (m *previewCDPManager) startSweeper() {
	m.mu.Lock()
	if m.sweeping {
		m.mu.Unlock()
		return
	}
	m.sweeping = true
	m.mu.Unlock()

	go func() {
		for {
			timer := time.NewTimer(m.sweepInterval())
			select {
			case <-timer.C:
			case <-m.sweepWakeCh:
				timer.Stop()
				continue
			}
			m.revalidate(context.Background())
			m.mu.Lock()
			if len(m.sessions) == 0 {
				m.sweeping = false
				m.mu.Unlock()
				return
			}
			m.mu.Unlock()
		}
	}()
}

func (m *previewCDPManager) getOrCreateSession(pod model.Pod, userID, authSessionID string) *podCDPSession {
	m.mu.Lock()
	if sess, ok := m.sessions[pod.ID]; ok {
		sess.mu.Lock()
		if !sess.closed {
			sess.pod = pod
			if userID != "" {
				sess.ownerUserID = userID
			}
			if authSessionID != "" {
				sess.lastAuthSessionID = authSessionID
			}
			if sess.idleTimer != nil {
				sess.idleTimer.Stop()
				sess.idleTimer = nil
			}
			sess.idleSeq++
			sess.mu.Unlock()
			m.mu.Unlock()
			m.startSweeper()
			return sess
		}
		sess.mu.Unlock()
	}

	ctx, cancel := context.WithCancel(context.Background())
	sess := &podCDPSession{
		mgr:               m,
		podID:             pod.ID,
		pod:               pod,
		ownerUserID:       userID,
		lastAuthSessionID: authSessionID,
		ctx:               ctx,
		cancel:            cancel,
		viewport:          defaultCDPViewport(),
		viewers:           make(map[*cdpViewer]struct{}),
	}
	m.sessions[pod.ID] = sess
	m.mu.Unlock()
	m.startSweeper()
	return sess
}

func (m *previewCDPManager) peekSession(podID string) *podCDPSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess := m.sessions[podID]
	if sess == nil {
		return nil
	}
	sess.mu.Lock()
	closed := sess.closed
	sess.mu.Unlock()
	if closed {
		return nil
	}
	return sess
}

func (s *podCDPSession) beginOp() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.activeOps++
	if s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
	s.idleSeq++
	return true
}

func (s *podCDPSession) endOp() {
	s.mu.Lock()
	if s.activeOps > 0 {
		s.activeOps--
	}
	s.scheduleIdleStopLocked()
	s.mu.Unlock()
}

func (s *podCDPSession) addViewer(v *cdpViewer) (status cdpStatusMsg, hasConn bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return cdpStatusMsg{Type: "status", Status: "stopped", Viewport: s.viewport}, false
	}
	s.viewers[v] = struct{}{}
	if v.userID != "" {
		s.ownerUserID = v.userID
	}
	if v.authSessionID != "" {
		s.lastAuthSessionID = v.authSessionID
	}
	if s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
	s.idleSeq++

	st := "stopped"
	if s.cdp != nil && s.port > 0 {
		st = "live"
	} else if s.cdp != nil {
		st = "connecting"
	}
	return cdpStatusMsg{
		Type:     "status",
		Status:   st,
		Port:     s.port,
		Path:     s.path,
		URL:      s.currentURL,
		Viewport: s.viewport,
	}, s.cdp != nil
}

func (s *podCDPSession) removeViewer(v *cdpViewer) {
	var stopCastConn *cdpConn
	s.mu.Lock()
	delete(s.viewers, v)
	if len(s.viewers) == 0 && s.screencasting && s.cdp != nil {
		s.screencasting = false
		stopCastConn = s.cdp
	}
	s.scheduleIdleStopLocked()
	s.mu.Unlock()

	if stopCastConn != nil {
		stopCastConn.sendAsync("Page.stopScreencast", map[string]any{})
	}
}

func (s *podCDPSession) scheduleIdleStopLocked() {
	if s.closed || len(s.viewers) > 0 || s.activeOps > 0 {
		return
	}
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
	s.idleSeq++
	seq := s.idleSeq
	// Read idleGrace atomically without ever acquiring mgr.mu under sess.mu.
	grace := s.mgr.idleGrace()

	s.idleTimer = time.AfterFunc(grace, func() {
		s.mgr.onIdleTimeout(s, seq)
	})
}

func (m *previewCDPManager) onIdleTimeout(sess *podCDPSession, seq uint64) {
	// Serialize idle teardown with per-Pod EnsurePodCDP so a timed-out old
	// session can never kill a freshly reconnected session's Chromium process.
	gate := m.podLifecycleLock(sess.podID)
	gate.Lock()
	defer gate.Unlock()

	m.mu.Lock()
	sess.mu.Lock()
	if sess.closed || len(sess.viewers) > 0 || sess.activeOps > 0 || sess.idleSeq != seq || m.sessions[sess.podID] != sess {
		sess.mu.Unlock()
		m.mu.Unlock()
		return
	}
	delete(m.sessions, sess.podID)
	delete(m.podPorts, sess.podID)
	sess.closed = true
	pod := sess.pod
	cdp := sess.cdp
	sess.cdp = nil
	sess.screencasting = false
	sess.consoleErrors = nil
	sess.pendingNavURL = ""
	cancelFn := sess.cancel
	sess.mu.Unlock()
	m.mu.Unlock()

	if cdp != nil {
		cdp.close()
	}
	if cancelFn != nil {
		cancelFn()
	}
	if m.sandbox != nil && pod.ID != "" && m.peekSession(pod.ID) == nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), stopPodCDPTimeout)
		defer cancel()
		_ = m.sandbox.StopPodCDP(stopCtx, pod)
	}
}

func (s *podCDPSession) broadcastStatus(statusName, errMsg string) {
	s.mu.Lock()
	msg := cdpStatusMsg{
		Type:     "status",
		Status:   statusName,
		Port:     s.port,
		Path:     s.path,
		URL:      s.currentURL,
		Viewport: s.viewport,
		Error:    errMsg,
	}
	viewers := make([]*cdpViewer, 0, len(s.viewers))
	for v := range s.viewers {
		viewers = append(viewers, v)
	}
	s.mu.Unlock()

	for _, v := range viewers {
		v.enqueueControl(msg)
	}
}

// ensureConnectedLocked guarantees s.cdp is live. Caller MUST hold s.opMu.
func (s *podCDPSession) ensureConnectedLocked(ctx context.Context, wake bool) (*cdpConn, int, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, 0, errCDPClosed
	}
	if s.cdp != nil {
		conn, cdpPort := s.cdp, s.cdpPort
		s.mu.Unlock()
		return conn, cdpPort, nil
	}
	pod := s.pod
	s.mu.Unlock()

	if s.mgr.s.isPodLocked(pod) {
		return nil, 0, model.ErrPodLocked
	}

	gate := s.mgr.podLifecycleLock(pod.ID)
	gate.Lock()
	defer gate.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, 0, errCDPClosed
	}
	if s.cdp != nil {
		conn, cdpPort := s.cdp, s.cdpPort
		s.mu.Unlock()
		return conn, cdpPort, nil
	}
	vp := s.viewport
	s.mu.Unlock()

	if s.mgr.s.isPodLocked(pod) {
		return nil, 0, model.ErrPodLocked
	}

	cdpPort, err := s.mgr.sandbox.EnsurePodCDP(ctx, pod, wake)
	if err != nil {
		return nil, 0, err
	}
	s.mgr.setPodCDPPort(pod.ID, cdpPort)

	targetID, wsPath, err := discoverOrCreateCDPPageTarget(ctx, s.mgr.sandbox, pod, cdpPort)
	if err != nil {
		return nil, 0, err
	}

	// Set targetID before opening the WebSocket so initial Target.targetCreated
	// events arriving during Target.setDiscoverTargets recognize our primary tab.
	s.mu.Lock()
	s.targetID = targetID
	s.mainFrameID = ""
	s.consoleErrors = nil
	s.pendingNavURL = ""
	s.mu.Unlock()

	var connRef atomic.Pointer[cdpConn]
	var readyConn *cdpConn
	var readyMu sync.Mutex
	getConn := func() *cdpConn {
		if c := connRef.Load(); c != nil {
			return c
		}
		readyMu.Lock()
		c := readyConn
		readyMu.Unlock()
		return c
	}

	readyMu.Lock()
	conn, err := dialCDPWebSocket(
		ctx,
		s.mgr.sandbox,
		pod,
		cdpPort,
		wsPath,
		func(method string, params json.RawMessage) {
			s.handleCDPEvent(getConn(), cdpPort, method, params)
		},
		func() {
			s.handleCDPDisconnect(getConn())
		},
	)
	if err == nil {
		readyConn = conn
		connRef.Store(conn)
	}
	readyMu.Unlock()
	if err != nil {
		return nil, 0, err
	}

	if err := conn.call(ctx, "Page.enable", map[string]any{}, nil); err != nil {
		conn.close()
		return nil, 0, err
	}
	if err := conn.call(ctx, "Runtime.enable", map[string]any{}, nil); err != nil {
		conn.close()
		return nil, 0, err
	}
	if err := conn.call(ctx, "Log.enable", map[string]any{}, nil); err != nil {
		conn.close()
		return nil, 0, err
	}
	var ftRes struct {
		FrameTree struct {
			Frame struct {
				ID string `json:"id"`
			} `json:"frame"`
		} `json:"frameTree"`
	}
	if err := conn.call(ctx, "Page.getFrameTree", map[string]any{}, &ftRes); err == nil && ftRes.FrameTree.Frame.ID != "" {
		s.mu.Lock()
		s.mainFrameID = ftRes.FrameTree.Frame.ID
		s.mu.Unlock()
	}

	// Mandatory Fetch request guard and Target discovery guard (fail closed if
	// either cannot be enabled so Chromium never runs unmonitored).
	if err := conn.call(ctx, "Fetch.enable", map[string]any{
		"patterns": []map[string]any{{"urlPattern": "*", "requestStage": "Request"}},
	}, nil); err != nil {
		conn.close()
		return nil, 0, fmt.Errorf("preview cdp: enable Fetch guard: %w", err)
	}
	if err := conn.call(ctx, "Target.setDiscoverTargets", map[string]any{
		"discover": true,
	}, nil); err != nil {
		conn.close()
		return nil, 0, fmt.Errorf("preview cdp: enable Target guard: %w", err)
	}
	if err := applyCDPViewport(ctx, conn, vp); err != nil {
		conn.close()
		return nil, 0, err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		conn.close()
		return nil, 0, errCDPClosed
	}
	s.cdp = conn
	s.cdpPort = cdpPort
	needCast := len(s.viewers) > 0
	s.screencasting = needCast
	s.mu.Unlock()

	if needCast {
		_ = startCDPScreencast(ctx, conn, vp)
	}
	return conn, cdpPort, nil
}

func applyCDPViewport(ctx context.Context, conn *cdpConn, vp cdpViewportState) error {
	w := clampViewportDim(vp.Width, cdpDefaultViewportWidth)
	h := clampViewportDim(vp.Height, cdpDefaultViewportHeight)
	dpr := clampViewportDPR(vp.DPR)
	return conn.call(ctx, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width":             w,
		"height":            h,
		"deviceScaleFactor": dpr,
		"mobile":            vp.Mobile,
	}, nil)
}

func startCDPScreencast(ctx context.Context, conn *cdpConn, vp cdpViewportState) error {
	maxW, maxH := screencastPhysicalDims(vp)
	return conn.call(ctx, "Page.startScreencast", map[string]any{
		"format":        "jpeg",
		"quality":       cdpScreencastQuality,
		"maxWidth":      maxW,
		"maxHeight":     maxH,
		"everyNthFrame": 1,
	}, nil)
}

func (s *podCDPSession) ensureScreencastLocked(ctx context.Context, conn *cdpConn) {
	s.mu.Lock()
	if s.closed || s.cdp != conn || len(s.viewers) == 0 || s.screencasting {
		s.mu.Unlock()
		return
	}
	s.screencasting = true
	vp := s.viewport
	s.mu.Unlock()
	_ = startCDPScreencast(ctx, conn, vp)
}

func (s *podCDPSession) handleCDPDisconnect(closedConn *cdpConn) {
	s.mu.Lock()
	if s.closed || closedConn == nil || s.cdp != closedConn {
		s.mu.Unlock()
		return
	}
	s.cdp = nil
	s.screencasting = false
	s.consoleErrors = nil
	s.pendingNavURL = ""
	msg := cdpStatusMsg{
		Type:     "status",
		Status:   "stopped",
		Port:     s.port,
		Path:     s.path,
		URL:      s.currentURL,
		Viewport: s.viewport,
	}
	viewers := make([]*cdpViewer, 0, len(s.viewers))
	for v := range s.viewers {
		viewers = append(viewers, v)
	}
	s.mu.Unlock()

	for _, v := range viewers {
		v.enqueueControl(msg)
	}
}

func (s *podCDPSession) handleCDPEvent(conn *cdpConn, cdpPort int, method string, params json.RawMessage) {
	if conn == nil {
		return
	}
	s.mu.Lock()
	stale := s.closed || (s.cdp != nil && s.cdp != conn)
	s.mu.Unlock()
	if stale {
		return
	}
	switch method {
	case "Target.targetCreated":
		var ev struct {
			TargetInfo struct {
				TargetID string `json:"targetId"`
				Type     string `json:"type"`
				URL      string `json:"url"`
				OpenerID string `json:"openerId"`
			} `json:"targetInfo"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return
		}
		if !strings.EqualFold(ev.TargetInfo.Type, "page") || ev.TargetInfo.TargetID == "" {
			return
		}
		s.mu.Lock()
		primaryID := s.targetID
		s.mu.Unlock()
		if primaryID != "" && ev.TargetInfo.TargetID != primaryID {
			// Immediately close any popup / secondary page target (window.open or
			// target="_blank") so it can never bypass Fetch / frame guards or leak tabs.
			conn.sendAsync("Target.closeTarget", map[string]any{"targetId": ev.TargetInfo.TargetID})
			if ev.TargetInfo.OpenerID == primaryID && ev.TargetInfo.URL != "" && ev.TargetInfo.URL != "about:blank" {
				if isAllowedCDPTopNavigationURL(ev.TargetInfo.URL, cdpPort) {
					conn.sendAsync("Page.navigate", map[string]any{"url": ev.TargetInfo.URL})
				} else {
					s.broadcastStatus("error", "blocked popup navigation to non-loopback URL")
				}
			}
		}

	case "Fetch.requestPaused":
		var ev struct {
			RequestID string `json:"requestId"`
			FrameID   string `json:"frameId"`
			Request   struct {
				URL string `json:"url"`
			} `json:"request"`
			ResourceType string `json:"resourceType"`
		}
		if json.Unmarshal(params, &ev) != nil || ev.RequestID == "" {
			return
		}
		s.mu.Lock()
		mainFrameID := s.mainFrameID
		s.mu.Unlock()

		isTopDoc := strings.EqualFold(ev.ResourceType, "Document") &&
			(mainFrameID == "" || ev.FrameID == "" || ev.FrameID == mainFrameID)
		var allowed bool
		if isTopDoc {
			allowed = isAllowedCDPTopNavigationURL(ev.Request.URL, cdpPort)
		} else {
			allowed = isAllowedCDPSubresourceURL(ev.Request.URL, cdpPort)
		}
		if allowed {
			conn.sendAsync("Fetch.continueRequest", map[string]any{"requestId": ev.RequestID})
		} else {
			conn.sendAsync("Fetch.failRequest", map[string]any{
				"requestId":   ev.RequestID,
				"errorReason": "BlockedByClient",
			})
		}

	case "Page.frameNavigated":
		var ev struct {
			Frame struct {
				ID          string `json:"id"`
				ParentID    string `json:"parentId"`
				URL         string `json:"url"`
				URLFragment string `json:"urlFragment"`
			} `json:"frame"`
		}
		if json.Unmarshal(params, &ev) != nil || ev.Frame.ParentID != "" || ev.Frame.URL == "" {
			return
		}
		s.mu.Lock()
		if ev.Frame.ID != "" && s.mainFrameID == "" {
			s.mainFrameID = ev.Frame.ID
		}
		if s.pendingNavURL != "" && pendingNavURLMatches(s.pendingNavURL, ev.Frame.URL) {
			s.pendingNavURL = ""
		} else {
			s.pendingNavURL = ""
			s.consoleErrors = nil
		}
		s.mu.Unlock()
		if !isAllowedCDPTopNavigationURL(ev.Frame.URL, cdpPort) {
			conn.sendAsync("Page.navigate", map[string]any{"url": "about:blank"})
			s.broadcastStatus("error", "blocked navigation to non-loopback URL")
			return
		}
		frameURL := ev.Frame.URL
		if ev.Frame.URLFragment != "" && !strings.Contains(frameURL, "#") {
			if strings.HasPrefix(ev.Frame.URLFragment, "#") {
				frameURL += ev.Frame.URLFragment
			} else {
				frameURL += "#" + ev.Frame.URLFragment
			}
		}
		if p, newPath, ok := parseLoopbackFrameURL(frameURL); ok {
			s.mu.Lock()
			s.port = p
			s.path = newPath
			s.currentURL = frameURL
			s.mu.Unlock()
			s.broadcastStatus("live", "")
		}

	case "Runtime.consoleAPICalled":
		var ev struct {
			Type string            `json:"type"`
			Args []cdpRemoteObject `json:"args"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return
		}
		switch strings.ToLower(ev.Type) {
		case "error", "assert":
		default:
			return
		}
		parts := make([]string, 0, len(ev.Args))
		for _, arg := range ev.Args {
			if formatted := cleanSingleLine(formatCDPConsoleArg(arg)); formatted != "" {
				parts = append(parts, formatted)
			}
		}
		msg := strings.Join(parts, " ")
		if strings.EqualFold(ev.Type, "assert") {
			if msg == "" {
				msg = "Assertion failed"
			} else if !strings.HasPrefix(msg, "Assertion failed") {
				msg = "Assertion failed: " + msg
			}
		}
		s.appendConsoleError(msg)

	case "Runtime.exceptionThrown":
		var ev struct {
			ExceptionDetails cdpExceptionDetails `json:"exceptionDetails"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return
		}
		s.appendConsoleError(formatCDPExceptionDetails(ev.ExceptionDetails))

	case "Log.entryAdded":
		var ev struct {
			Entry struct {
				Level      string `json:"level"`
				Text       string `json:"text"`
				URL        string `json:"url"`
				LineNumber int    `json:"lineNumber"`
			} `json:"entry"`
		}
		if json.Unmarshal(params, &ev) != nil || !strings.EqualFold(ev.Entry.Level, "error") {
			return
		}
		msg := cleanSingleLine(ev.Entry.Text)
		if u := cleanSingleLine(ev.Entry.URL); u != "" && !strings.Contains(msg, u) {
			if ev.Entry.LineNumber > 0 {
				if msg != "" {
					msg = fmt.Sprintf("%s (%s:%d)", msg, u, ev.Entry.LineNumber)
				} else {
					msg = fmt.Sprintf("%s:%d", u, ev.Entry.LineNumber)
				}
			} else if msg != "" {
				msg = fmt.Sprintf("%s (%s)", msg, u)
			} else {
				msg = u
			}
		}
		s.appendConsoleError(msg)

	case "Page.screencastFrame":
		var ev struct {
			Data      string `json:"data"`
			SessionID int    `json:"sessionId"`
			Metadata  struct {
				DeviceWidth  float64 `json:"deviceWidth"`
				DeviceHeight float64 `json:"deviceHeight"`
			} `json:"metadata"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return
		}
		// Immediately ACK Chromium so screencast streaming stays smooth even
		// when a slow WebSocket viewer is conflating frames.
		conn.sendAsync("Page.screencastFrameAck", map[string]any{"sessionId": ev.SessionID})

		s.mu.Lock()
		w := int(math.Round(ev.Metadata.DeviceWidth))
		h := int(math.Round(ev.Metadata.DeviceHeight))
		if w <= 0 {
			w = s.viewport.Width
		}
		if h <= 0 {
			h = s.viewport.Height
		}
		dpr := clampViewportDPR(s.viewport.DPR)
		frame := cdpFrameMsg{
			Type:      "frame",
			Data:      ev.Data,
			Width:     w,
			Height:    h,
			DPR:       dpr,
			SessionID: ev.SessionID,
		}
		viewers := make([]*cdpViewer, 0, len(s.viewers))
		for v := range s.viewers {
			viewers = append(viewers, v)
		}
		s.mu.Unlock()

		for _, v := range viewers {
			v.enqueueFrame(frame)
		}
	}
}

func (s *podCDPSession) navigate(ctx context.Context, port int, path string, wake bool) error {
	if !s.beginOp() {
		return errCDPClosed
	}
	defer s.endOp()

	s.opMu.Lock()
	defer s.opMu.Unlock()

	// Pre-validate port/path before starting Chromium.
	cleanPath, _, err := buildLoopbackPreviewURL(port, path, 0)
	if err != nil {
		return err
	}

	conn, cdpPort, err := s.ensureConnectedLocked(ctx, wake)
	if err != nil {
		return err
	}
	cleanPath, targetURL, err := buildLoopbackPreviewURL(port, cleanPath, cdpPort)
	if err != nil {
		return err
	}

	s.mu.Lock()
	s.consoleErrors = nil
	s.pendingNavURL = targetURL
	s.port = port
	s.path = cleanPath
	s.currentURL = targetURL
	s.mu.Unlock()
	s.broadcastStatus("connecting", "")

	var navRes struct {
		FrameID   string `json:"frameId"`
		ErrorText string `json:"errorText"`
	}
	if err := conn.call(ctx, "Page.navigate", map[string]any{"url": targetURL}, &navRes); err != nil {
		s.mu.Lock()
		if s.pendingNavURL == targetURL {
			s.pendingNavURL = ""
		}
		s.mu.Unlock()
		return err
	}
	if navRes.FrameID != "" {
		s.mu.Lock()
		if s.mainFrameID == "" {
			s.mainFrameID = navRes.FrameID
		}
		s.mu.Unlock()
	}
	if navRes.ErrorText != "" {
		s.mu.Lock()
		if s.pendingNavURL == targetURL {
			s.pendingNavURL = ""
		}
		s.mu.Unlock()
		return fmt.Errorf("navigation failed: %s", navRes.ErrorText)
	}
	s.ensureScreencastLocked(ctx, conn)
	s.broadcastStatus("live", "")
	return nil
}

func (s *podCDPSession) setViewport(ctx context.Context, vp cdpViewportState, mobileOverride *bool) error {
	if !s.beginOp() {
		return errCDPClosed
	}
	defer s.endOp()

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	curVP := s.viewport
	s.mu.Unlock()

	rawMode := vp.Mode
	if vp.Mode == "" {
		vp.Mode = curVP.Mode
	}
	if vp.Mode != "fixed" {
		vp.Mode = "responsive"
	}
	defW := curVP.Width
	if defW <= 0 {
		defW = cdpDefaultViewportWidth
	}
	defH := curVP.Height
	if defH <= 0 {
		defH = cdpDefaultViewportHeight
	}
	vp.Width = clampViewportDim(vp.Width, defW)
	vp.Height = clampViewportDim(vp.Height, defH)
	if vp.DPR <= 0 && !math.IsNaN(vp.DPR) {
		if curVP.Mode != "fixed" && vp.Mode == "fixed" {
			vp.DPR = 1
		} else {
			vp.DPR = clampViewportDPR(curVP.DPR)
		}
	} else {
		vp.DPR = clampViewportDPR(vp.DPR)
	}
	if mobileOverride != nil {
		vp.Mobile = *mobileOverride
	} else if rawMode == "responsive" || vp.Mode == "responsive" {
		vp.Mobile = false
	} else {
		vp.Mobile = curVP.Mobile
	}

	s.mu.Lock()
	changed := vp != curVP
	conn := s.cdp
	if conn == nil {
		s.viewport = vp
	}
	live := conn != nil && s.port > 0
	s.mu.Unlock()

	if conn != nil && changed {
		if err := applyCDPViewport(ctx, conn, vp); err != nil {
			return err
		}
		s.mu.Lock()
		s.viewport = vp
		casting := !s.closed && s.cdp == conn && s.screencasting && len(s.viewers) > 0
		live = s.cdp != nil && s.port > 0
		s.mu.Unlock()
		if casting {
			_ = startCDPScreencast(ctx, conn, vp)
		}
	}
	if live {
		s.broadcastStatus("live", "")
	} else {
		s.broadcastStatus("stopped", "")
	}
	return nil
}

func (s *podCDPSession) historyStep(ctx context.Context, delta int) error {
	if !s.beginOp() {
		return errCDPClosed
	}
	defer s.endOp()

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	conn := s.cdp
	cdpPort := s.cdpPort
	s.mu.Unlock()
	if conn == nil {
		return errors.New("no active live preview session")
	}

	var hist struct {
		CurrentIndex int `json:"currentIndex"`
		Entries      []struct {
			ID  int    `json:"id"`
			URL string `json:"url"`
		} `json:"entries"`
	}
	if err := conn.call(ctx, "Page.getNavigationHistory", map[string]any{}, &hist); err != nil {
		return err
	}
	idx := hist.CurrentIndex + delta
	if idx < 0 || idx >= len(hist.Entries) {
		return nil
	}
	target := hist.Entries[idx]
	if !isAllowedCDPTopNavigationURL(target.URL, cdpPort) {
		return errors.New("history entry points to a blocked non-loopback URL")
	}
	s.mu.Lock()
	s.consoleErrors = nil
	s.pendingNavURL = target.URL
	s.mu.Unlock()
	if err := conn.call(ctx, "Page.navigateToHistoryEntry", map[string]any{"entryId": target.ID}, nil); err != nil {
		s.mu.Lock()
		if s.pendingNavURL == target.URL {
			s.pendingNavURL = ""
		}
		s.mu.Unlock()
		return err
	}
	if p, newPath, ok := parseLoopbackFrameURL(target.URL); ok {
		s.mu.Lock()
		s.port = p
		s.path = newPath
		s.currentURL = target.URL
		s.mu.Unlock()
		s.broadcastStatus("live", "")
	}
	return nil
}

func (s *podCDPSession) reload(ctx context.Context) error {
	if !s.beginOp() {
		return errCDPClosed
	}
	defer s.endOp()

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	conn := s.cdp
	if conn != nil {
		s.consoleErrors = nil
		s.pendingNavURL = ""
	}
	s.mu.Unlock()
	if conn == nil {
		return errors.New("no active live preview session")
	}
	return conn.call(ctx, "Page.reload", map[string]any{}, nil)
}

type cdpRemoteObject struct {
	Type                string          `json:"type"`
	Subtype             string          `json:"subtype,omitempty"`
	ClassName           string          `json:"className,omitempty"`
	Value               json.RawMessage `json:"value,omitempty"`
	UnserializableValue string          `json:"unserializableValue,omitempty"`
	Description         string          `json:"description,omitempty"`
	Preview             *struct {
		Description string `json:"description,omitempty"`
		Overflow    bool   `json:"overflow,omitempty"`
		Properties  []struct {
			Name  string `json:"name"`
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"properties,omitempty"`
	} `json:"preview,omitempty"`
}

type cdpStackTrace struct {
	CallFrames []struct {
		FunctionName string `json:"functionName"`
		URL          string `json:"url"`
		LineNumber   int    `json:"lineNumber"`
		ColumnNumber int    `json:"columnNumber"`
	} `json:"callFrames"`
}

type cdpExceptionDetails struct {
	ExceptionID  int              `json:"exceptionId"`
	Text         string           `json:"text"`
	LineNumber   int              `json:"lineNumber"`
	ColumnNumber int              `json:"columnNumber"`
	URL          string           `json:"url"`
	StackTrace   *cdpStackTrace   `json:"stackTrace,omitempty"`
	Exception    *cdpRemoteObject `json:"exception,omitempty"`
}

func cleanSingleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= maxRunes-1 {
			break
		}
		b.WriteRune(r)
		count++
	}
	b.WriteRune('…')
	return b.String()
}

func truncateEvalResult(s string) string {
	if len(s) <= cdpMaxEvalResultBytes && utf8.RuneCountInString(s) <= cdpMaxEvalResultRunes {
		return s
	}
	suffixRunes := utf8.RuneCountInString(cdpEvalTruncSuffix)
	maxBodyBytes := cdpMaxEvalResultBytes - len(cdpEvalTruncSuffix)
	maxBodyRunes := cdpMaxEvalResultRunes - suffixRunes
	var b strings.Builder
	runeCount := 0
	for _, r := range s {
		rl := utf8.RuneLen(r)
		if rl < 0 {
			rl = 3
		}
		if runeCount+1 > maxBodyRunes || b.Len()+rl > maxBodyBytes {
			break
		}
		b.WriteRune(r)
		runeCount++
	}
	b.WriteString(cdpEvalTruncSuffix)
	return b.String()
}

func compactJSONRaw(raw json.RawMessage) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return strings.TrimSpace(string(raw))
	}
	return buf.String()
}

func formatCDPConsoleArg(arg cdpRemoteObject) string {
	if arg.Type == "undefined" && len(arg.Value) == 0 {
		return "undefined"
	}
	if arg.Subtype == "null" && len(arg.Value) == 0 {
		return "null"
	}
	if len(arg.Value) > 0 {
		if arg.Type == "string" {
			var str string
			if err := json.Unmarshal(arg.Value, &str); err == nil {
				return str
			}
		}
		return compactJSONRaw(arg.Value)
	}
	if arg.UnserializableValue != "" {
		return arg.UnserializableValue
	}
	if arg.Subtype != "error" && arg.Preview != nil && len(arg.Preview.Properties) > 0 &&
		(arg.Description == "" || arg.Description == "Object" || strings.HasPrefix(arg.Description, "Array(")) {
		isArr := arg.Subtype == "array"
		items := make([]string, 0, len(arg.Preview.Properties)+1)
		for _, p := range arg.Preview.Properties {
			val := p.Value
			if p.Type == "string" {
				val = strconv.Quote(val)
			}
			if isArr {
				items = append(items, val)
			} else {
				items = append(items, p.Name+": "+val)
			}
		}
		if arg.Preview.Overflow {
			items = append(items, "…")
		}
		if isArr {
			return "[" + strings.Join(items, ", ") + "]"
		}
		return "{" + strings.Join(items, ", ") + "}"
	}
	if arg.Description != "" {
		return arg.Description
	}
	if arg.ClassName != "" {
		return arg.ClassName
	}
	return arg.Type
}

func formatCDPExceptionDetails(d cdpExceptionDetails) string {
	text := cleanSingleLine(d.Text)
	var desc string
	if d.Exception != nil {
		desc = cleanSingleLine(formatCDPConsoleArg(*d.Exception))
	}
	var msg string
	switch {
	case text != "" && desc != "":
		switch {
		case strings.Contains(desc, text):
			msg = desc
		case strings.Contains(text, desc):
			msg = text
		case strings.HasSuffix(text, ":") || text == "Uncaught" || text == "Uncaught (in promise)":
			msg = text + " " + desc
		default:
			msg = text + ": " + desc
		}
	case desc != "":
		msg = desc
	default:
		msg = text
	}

	locURL := cleanSingleLine(d.URL)
	line := d.LineNumber
	col := d.ColumnNumber
	if locURL == "" && d.StackTrace != nil && len(d.StackTrace.CallFrames) > 0 {
		top := d.StackTrace.CallFrames[0]
		locURL = cleanSingleLine(top.URL)
		if line == 0 {
			line = top.LineNumber
			col = top.ColumnNumber
		}
	}
	if locURL != "" && !strings.Contains(msg, locURL) {
		var loc string
		switch {
		case line > 0 && col > 0:
			loc = fmt.Sprintf("%s:%d:%d", locURL, line, col)
		case line > 0:
			loc = fmt.Sprintf("%s:%d", locURL, line)
		default:
			loc = locURL
		}
		if msg != "" {
			msg = fmt.Sprintf("%s (%s)", msg, loc)
		} else {
			msg = loc
		}
	} else if locURL == "" && line > 0 && !strings.Contains(msg, fmt.Sprintf(":%d", line)) {
		if msg != "" {
			msg = fmt.Sprintf("%s (line %d)", msg, line)
		} else {
			msg = fmt.Sprintf("line %d", line)
		}
	}
	if msg == "" {
		msg = "Uncaught exception"
	}
	return msg
}

func formatCDPEvalResult(obj cdpRemoteObject) string {
	if obj.Type == "undefined" && len(obj.Value) == 0 {
		return "undefined"
	}
	if obj.UnserializableValue != "" {
		return truncateEvalResult(obj.UnserializableValue)
	}
	if len(obj.Value) > 0 {
		return truncateEvalResult(compactJSONRaw(obj.Value))
	}
	if obj.Subtype == "null" {
		return "null"
	}
	if obj.Description != "" {
		return truncateEvalResult(obj.Description)
	}
	if obj.ClassName != "" {
		return truncateEvalResult(obj.ClassName)
	}
	if obj.Type != "" {
		return truncateEvalResult(obj.Type)
	}
	return "undefined"
}

func (s *podCDPSession) appendConsoleError(raw string) {
	msg := truncateRunes(cleanSingleLine(raw), cdpMaxConsoleErrorRunes)
	if msg == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if n := len(s.consoleErrors); n > 0 && s.consoleErrors[n-1] == msg {
		return
	}
	if len(s.consoleErrors) >= cdpMaxConsoleErrors {
		copy(s.consoleErrors, s.consoleErrors[1:])
		s.consoleErrors[len(s.consoleErrors)-1] = msg
		return
	}
	s.consoleErrors = append(s.consoleErrors, msg)
}

func (s *podCDPSession) evaluateJSLocked(ctx context.Context, conn *cdpConn, pod model.Pod, expr string) (evalResult string, evalError string, fatalErr error) {
	timeout := s.mgr.evalTimeout()
	evalCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	timeoutMS := int(timeout / time.Millisecond)
	if timeoutMS < 1 {
		timeoutMS = 1
	}

	var resp struct {
		Result           cdpRemoteObject      `json:"result"`
		ExceptionDetails *cdpExceptionDetails `json:"exceptionDetails,omitempty"`
	}
	err := conn.call(evalCtx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"awaitPromise":  true,
		"returnByValue": true,
		"timeout":       timeoutMS,
	}, &resp)
	if err != nil {
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		if errors.Is(err, errCDPClosed) || s.ctx.Err() != nil {
			if s.mgr.s.isPodLocked(pod) {
				return "", "", model.ErrPodLocked
			}
			return "", "", errCDPClosed
		}
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(strings.ToLower(err.Error()), "execution was terminated") {
			return "", truncateRunes(fmt.Sprintf("eval_js timed out after %s", timeout), cdpMaxEvalErrorRunes), nil
		}
		return "", truncateRunes(cleanSingleLine(err.Error()), cdpMaxEvalErrorRunes), nil
	}
	if resp.ExceptionDetails != nil {
		return "", truncateRunes(formatCDPExceptionDetails(*resp.ExceptionDetails), cdpMaxEvalErrorRunes), nil
	}
	return formatCDPEvalResult(resp.Result), "", nil
}

type screenshotCaptureOpts struct {
	Port       int     // 0 = reuse current live session
	Path       string  // "" = reuse current live session when Port==0 or Port==curPort, else "/"
	Width      int     // 0 = keep current live viewport width (or 1280 on fresh open)
	Height     int     // 0 = keep current live viewport height (or 800 on fresh open)
	DPR        float64 // 0 = keep current live DPR (or 1 on fresh open)
	Viewport   *cdpViewportState
	FullPage   bool
	WaitMs     int
	OutputPath string
	Wake       bool
}

type screenshotCaptureResult struct {
	Path   string `json:"path"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Bytes  int64  `json:"bytes"`
}

func clampWaitMs(ms int) int {
	if ms < 0 {
		return 0
	}
	if ms > cdpMaxWaitMS {
		return cdpMaxWaitMS
	}
	return ms
}

// captureScreenshot saves an exact-state PNG screenshot of the Pod's shared
// live CDP page without reloading when the live session already matches
// (or when Port/Path are omitted).
func (s *podCDPSession) captureScreenshot(ctx context.Context, opts screenshotCaptureOpts) (screenshotCaptureResult, error) {
	if opts.OutputPath != "" {
		clean, err := validateScreenshotOutputPath(opts.OutputPath)
		if err != nil {
			return screenshotCaptureResult{}, err
		}
		opts.OutputPath = clean
	}

	if !s.beginOp() {
		return screenshotCaptureResult{}, errCDPClosed
	}
	defer s.endOp()

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	curConn := s.cdp
	curPort := s.port
	curPath := s.path
	curVP := s.viewport
	pod := s.pod
	s.mu.Unlock()

	if s.mgr.s.isPodLocked(pod) {
		return screenshotCaptureResult{}, model.ErrPodLocked
	}

	// Determine whether we can capture the exact live page state WITHOUT reloading.
	hasLivePage := curConn != nil && curPort > 0
	needNavigate := false
	targetPort := curPort
	targetPath := curPath

	if !hasLivePage {
		if opts.Port <= 0 {
			return screenshotCaptureResult{}, errors.New("port is required when no live preview session is active")
		}
		targetPort = opts.Port
		targetPath = opts.Path
		if targetPath == "" {
			targetPath = "/"
		}
		if _, _, err := buildLoopbackPreviewURL(targetPort, targetPath, 0); err != nil {
			return screenshotCaptureResult{}, err
		}
		needNavigate = true
	} else {
		if opts.Port > 0 && opts.Port != curPort {
			targetPort = opts.Port
			targetPath = opts.Path
			if targetPath == "" {
				targetPath = "/"
			}
			needNavigate = true
		} else if opts.Path != "" && opts.Path != curPath {
			targetPath = opts.Path
			needNavigate = true
		}
		if needNavigate {
			if _, _, err := buildLoopbackPreviewURL(targetPort, targetPath, 0); err != nil {
				return screenshotCaptureResult{}, err
			}
		}
	}

	conn, cdpPort, err := s.ensureConnectedLocked(ctx, opts.Wake)
	if err != nil {
		return screenshotCaptureResult{}, err
	}

	// Apply viewport override only when requested (or via explicit Viewport).
	vpChanged := false
	nextVP := curVP
	if opts.Viewport != nil {
		nextVP = *opts.Viewport
		nextVP.Width = clampViewportDim(nextVP.Width, cdpDefaultViewportWidth)
		nextVP.Height = clampViewportDim(nextVP.Height, cdpDefaultViewportHeight)
		nextVP.DPR = clampViewportDPR(nextVP.DPR)
		vpChanged = nextVP != curVP
	} else {
		switchedToFixed := false
		if opts.Width > 0 {
			nextVP.Width = clampViewportDim(opts.Width, curVP.Width)
			nextVP.Mode = "fixed"
			switchedToFixed = true
			vpChanged = true
		}
		if opts.Height > 0 {
			nextVP.Height = clampViewportDim(opts.Height, curVP.Height)
			nextVP.Mode = "fixed"
			switchedToFixed = true
			vpChanged = true
		}
		if opts.DPR > 0 {
			nextVP.DPR = clampViewportDPR(opts.DPR)
			vpChanged = true
		} else if switchedToFixed && curVP.DPR != 1 {
			nextVP.DPR = 1
			vpChanged = true
		}
	}
	if vpChanged {
		if err := applyCDPViewport(ctx, conn, nextVP); err != nil {
			return screenshotCaptureResult{}, err
		}
		s.mu.Lock()
		s.viewport = nextVP
		casting := !s.closed && s.cdp == conn && s.screencasting && len(s.viewers) > 0
		s.mu.Unlock()
		if casting {
			_ = startCDPScreencast(ctx, conn, nextVP)
		}
	}

	if needNavigate {
		cleanPath, fullURL, err := buildLoopbackPreviewURL(targetPort, targetPath, cdpPort)
		if err != nil {
			return screenshotCaptureResult{}, err
		}
		s.mu.Lock()
		s.consoleErrors = nil
		s.pendingNavURL = fullURL
		s.mu.Unlock()
		var navRes struct {
			FrameID   string `json:"frameId"`
			ErrorText string `json:"errorText"`
		}
		if err := conn.call(ctx, "Page.navigate", map[string]any{"url": fullURL}, &navRes); err != nil {
			s.mu.Lock()
			if s.pendingNavURL == fullURL {
				s.pendingNavURL = ""
			}
			s.mu.Unlock()
			return screenshotCaptureResult{}, err
		}
		if navRes.FrameID != "" {
			s.mu.Lock()
			if s.mainFrameID == "" {
				s.mainFrameID = navRes.FrameID
			}
			s.mu.Unlock()
		}
		if navRes.ErrorText != "" {
			s.mu.Lock()
			if s.pendingNavURL == fullURL {
				s.pendingNavURL = ""
			}
			s.mu.Unlock()
			return screenshotCaptureResult{}, fmt.Errorf("navigation failed: %s", navRes.ErrorText)
		}
		s.mu.Lock()
		s.port = targetPort
		s.path = cleanPath
		s.currentURL = fullURL
		s.mu.Unlock()
		s.ensureScreencastLocked(ctx, conn)
		s.broadcastStatus("live", "")
	} else if vpChanged {
		s.broadcastStatus("live", "")
	}

	if waitMs := clampWaitMs(opts.WaitMs); waitMs > 0 {
		timer := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return screenshotCaptureResult{}, ctx.Err()
		case <-s.ctx.Done():
			timer.Stop()
			return screenshotCaptureResult{}, errCDPClosed
		}
	}

	return s.captureCurrentPagePNG(ctx, conn, pod, targetPort, nextVP, opts.FullPage, opts.OutputPath)
}

func (s *podCDPSession) captureCurrentPagePNG(ctx context.Context, conn *cdpConn, pod model.Pod, targetPort int, nextVP cdpViewportState, fullPage bool, outputPath string) (screenshotCaptureResult, error) {
	var capRes struct {
		Data string `json:"data"`
	}
	if err := conn.call(ctx, "Page.captureScreenshot", map[string]any{
		"format":                "png",
		"fromSurface":           true,
		"captureBeyondViewport": fullPage,
	}, &capRes); err != nil {
		return screenshotCaptureResult{}, err
	}
	if capRes.Data == "" {
		return screenshotCaptureResult{}, errors.New("cdp returned empty screenshot data")
	}
	pngBytes, err := base64.StdEncoding.DecodeString(capRes.Data)
	if err != nil {
		return screenshotCaptureResult{}, fmt.Errorf("decode screenshot png: %w", err)
	}

	imgW, imgH := pngDimensions(pngBytes)
	if imgW <= 0 || imgH <= 0 {
		imgW = nextVP.Width
		imgH = nextVP.Height
	}

	outPath := outputPath
	if outPath == "" {
		outPath = defaultScreenshotOutputPath(targetPort, imgW, imgH, s.mgr.now())
	}

	if s.mgr.s.isPodLocked(pod) {
		return screenshotCaptureResult{}, model.ErrPodLocked
	}
	written, err := s.mgr.sandbox.WriteWorkspaceFile(ctx, pod, outPath, bytes.NewReader(pngBytes))
	if err != nil {
		return screenshotCaptureResult{}, err
	}

	s.mgr.s.publishWorkspaceChanged(pod, []string{outPath}, "screenshot")
	return screenshotCaptureResult{
		Path:   outPath,
		Width:  imgW,
		Height: imgH,
		Bytes:  written,
	}, nil
}

// ClosePodCDPSessions tears down any active CDP preview session, closes all
// viewer WebSockets, and kills the Pod's local headless Chromium process.
func (s *Server) ClosePodCDPSessions(podID string) {
	if s.previewCDP != nil {
		s.previewCDP.closePod(podID, "locked")
	}
}

// stopPodCDPTimeout is how long the end of a preview session waits for that of its browser.
var stopPodCDPTimeout = 10 * time.Second

func (m *previewCDPManager) closePod(podID, statusReason string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	sess := m.sessions[podID]
	delete(m.sessions, podID)
	delete(m.podPorts, podID)
	m.mu.Unlock()
	if sess == nil {
		return
	}

	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return
	}
	sess.closed = true
	if sess.idleTimer != nil {
		sess.idleTimer.Stop()
		sess.idleTimer = nil
	}
	sess.idleSeq++
	pod := sess.pod
	cdp := sess.cdp
	sess.cdp = nil
	sess.screencasting = false
	sess.consoleErrors = nil
	sess.pendingNavURL = ""
	finalMsg := cdpStatusMsg{
		Type:     "status",
		Status:   statusReason,
		Port:     sess.port,
		Path:     sess.path,
		URL:      sess.currentURL,
		Viewport: sess.viewport,
	}
	viewers := make([]*cdpViewer, 0, len(sess.viewers))
	for v := range sess.viewers {
		viewers = append(viewers, v)
	}
	sess.viewers = make(map[*cdpViewer]struct{})
	cancelFn := sess.cancel
	sess.mu.Unlock()

	// 1. Close CDP socket first so any in-flight RPC holding opMu/podGate unblocks.
	if cdp != nil {
		cdp.close()
	}

	// 2. Kill the Pod's headless Chromium BEFORE waiting on any browser TCP
	// sockets, serialized by podLifecycleLock so a concurrent reconnect cannot race.
	if m.sandbox != nil && pod.ID != "" {
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			gate := m.podLifecycleLock(podID)
			gate.Lock()
			defer gate.Unlock()
			if m.peekSession(podID) == nil {
				stopCtx, cancel := context.WithTimeout(context.Background(), stopPodCDPTimeout)
				defer cancel()
				_ = m.sandbox.StopPodCDP(stopCtx, pod)
			}
		}()
		// Whoever starts it can hang. A lock goes on to reset the Pod, which ends both.
		select {
		case <-stopped:
		case <-time.After(stopPodCDPTimeout):
		}
	}

	// 3. Close all viewer sockets concurrently with a bounded 1s write deadline
	// so hung client sockets never stall Pod lock teardown or ResetPodVM.
	var wg sync.WaitGroup
	for _, v := range viewers {
		wg.Add(1)
		go func(viewer *cdpViewer) {
			defer wg.Done()
			viewer.closeWithStatus(&finalMsg)
		}(v)
	}
	wg.Wait()

	if cancelFn != nil {
		cancelFn()
	}
}

func (m *previewCDPManager) userLoginValid(ctx context.Context, podID, userID, authSessionID string) bool {
	if m == nil || m.s == nil || m.s.deps.Store == nil || userID == "" {
		return false
	}
	u, err := m.s.deps.Store.GetUser(ctx, userID)
	if err != nil || u.Disabled {
		return false
	}
	if ok, err := m.s.deps.Store.CheckPodAccess(ctx, userID, podID, model.PodRoleOwner); err != nil || !ok {
		return false
	}
	if m.s.deps.Cfg.EffectiveAuthMode() == "fido" {
		authStore, ok := m.s.deps.Store.(previewAuthStore)
		if !ok || authSessionID == "" {
			return false
		}
		login, err := authStore.GetAuthSession(ctx, authSessionID)
		if err != nil || login.User != userID || !m.now().Before(login.ExpiresAt) {
			return false
		}
	}
	return true
}

// revalidate drops viewers and tears down CDP sessions whose login has ended
// (including natural FIDO session TTL expiry), whose owner was disabled, or
// whose Pod was locked or deleted.
func (m *previewCDPManager) revalidate(ctx context.Context) {
	if m == nil || m.s == nil || m.s.deps.Store == nil {
		return
	}
	m.mu.Lock()
	list := make([]*podCDPSession, 0, len(m.sessions))
	for _, sess := range m.sessions {
		list = append(list, sess)
	}
	m.mu.Unlock()

	fidoMode := m.s.deps.Cfg.EffectiveAuthMode() == "fido"

	for _, sess := range list {
		pod, err := m.s.deps.Store.GetPod(ctx, sess.podID)
		if err != nil {
			m.closePod(sess.podID, "stopped")
			continue
		}
		if m.s.isPodLocked(pod) {
			m.closePod(sess.podID, "locked")
			continue
		}

		sess.mu.Lock()
		ownerID := sess.ownerUserID
		lastAuthID := sess.lastAuthSessionID
		viewers := make([]*cdpViewer, 0, len(sess.viewers))
		for v := range sess.viewers {
			viewers = append(viewers, v)
		}
		sess.mu.Unlock()

		var revoked []*cdpViewer
		validViewers := 0
		for _, v := range viewers {
			if !m.userLoginValid(ctx, pod.ID, v.userID, v.authSessionID) {
				revoked = append(revoked, v)
			} else {
				validViewers++
			}
		}
		for _, v := range revoked {
			sess.removeViewer(v)
			go v.closeWithStatus(&cdpStatusMsg{Type: "status", Status: "stopped", Viewport: defaultCDPViewport()})
		}

		// If all viewers were revoked (or an idle session's owner/login was
		// revoked or expired), tear down the Pod's CDP session immediately.
		if len(revoked) > 0 && validViewers == 0 {
			m.closePod(sess.podID, "stopped")
			continue
		}
		if len(viewers) == 0 && ownerID != "" {
			if fidoMode && lastAuthID != "" {
				if !m.userLoginValid(ctx, pod.ID, ownerID, lastAuthID) {
					m.closePod(sess.podID, "stopped")
				}
			} else {
				if ok, oerr := m.s.deps.Store.CheckPodAccess(ctx, ownerID, pod.ID, model.PodRoleOwner); oerr != nil || !ok {
					m.closePod(sess.podID, "stopped")
				} else if u, uerr := m.s.deps.Store.GetUser(ctx, ownerID); uerr != nil || u.Disabled {
					m.closePod(sess.podID, "stopped")
				}
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Server HTTP / WS Endpoints & PreviewController implementation
// ---------------------------------------------------------------------------

func (s *Server) previewCDPEnabled() bool {
	return s.previewCDP != nil && s.previewCDP.enabled()
}

func (s *Server) isPodInternalCDPPort(pod model.Pod, port int) bool {
	if port == sandbox.DefaultPodCDPPort {
		return true
	}
	if s.previewCDP != nil {
		if cp := s.previewCDP.activeCDPPort(pod.ID); cp > 0 && port == cp {
			return true
		}
	}
	if sb, ok := s.deps.Sandbox.(interface{ PodCDPPort(model.Pod) int }); ok {
		if cp := sb.PodCDPPort(pod); cp > 0 && port == cp {
			return true
		}
	}
	return false
}

// ValidatePreviewPort implements model.PreviewPortValidator so show_preview
// rejects internal CDP debugging ports even in pure iframe mode.
func (s *Server) ValidatePreviewPort(_ context.Context, pod model.Pod, port int) error {
	if port < 1 || port > 65535 {
		return errors.New("port must be between 1 and 65535")
	}
	if s.isPodInternalCDPPort(pod, port) {
		return errors.New("port cannot target the internal CDP debugging endpoint")
	}
	return nil
}

// handleConfig returns GET /api/config capability flags.
func (s *Server) handleConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, model.APIConfig{
		PodPreviewEnabled:    s.preview != nil,
		PodPreviewCDPEnabled: s.previewCDPEnabled(),
	})
}

func (s *Server) requirePodPreviewOwner(w http.ResponseWriter, r *http.Request) (model.Pod, model.User, bool) {
	pod, u, ok := s.requirePodAccess(w, r, r.PathValue("podID"), model.PodRoleOwner)
	if !ok {
		return model.Pod{}, model.User{}, false
	}
	// Strict owner-only check (no admin fallback onto legacy unowned Pods),
	// matching handleCreatePodPreviewSession.
	if allowed, err := s.deps.Store.CheckPodAccess(r.Context(), u.ID, pod.ID, model.PodRoleOwner); err != nil || !allowed {
		writeError(w, http.StatusNotFound, "not found")
		return model.Pod{}, model.User{}, false
	}
	return pod, u, true
}

// handlePodPreviewCDPWS serves GET /api/pods/{podID}/preview/cdp.
func (s *Server) handlePodPreviewCDPWS(w http.ResponseWriter, r *http.Request) {
	pod, u, ok := s.requirePodPreviewOwner(w, r)
	if !ok {
		return
	}
	if !s.previewCDPEnabled() {
		writeError(w, http.StatusServiceUnavailable, "CDP preview is unavailable")
		return
	}
	requireOrigin := s.deps.Cfg.EffectiveAuthMode() == "fido"
	if !s.checkWebSocketOrigin(w, r, requireOrigin) {
		return
	}
	if s.isPodLocked(pod) {
		s.ClosePodPreviewTunnels(pod.ID)
		s.ClosePodCDPSessions(pod.ID)
		writeJSON(w, http.StatusLocked, map[string]any{"error": "Pod is locked", "code": "pod_locked"})
		return
	}
	authSessionID := auth.SessionIDFromContext(r.Context())
	if requireOrigin && authSessionID == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	ws, err := upgradeWebSocket(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	sess := s.previewCDP.getOrCreateSession(pod, u.ID, authSessionID)
	viewer := newCDPViewer(ws, u.ID, authSessionID)
	go viewer.writerLoop()
	defer func() {
		sess.removeViewer(viewer)
		viewer.closeWithStatus(nil)
	}()

	q := r.URL.Query()
	var vpInitErr error
	if q.Get("dpr") != "" || q.Get("width") != "" || q.Get("height") != "" || q.Get("mode") != "" || q.Get("mobile") != "" {
		var qVP cdpViewportState
		var qMobPtr *bool
		hasQueryVP := false
		if qm := strings.TrimSpace(q.Get("mode")); qm == "fixed" || qm == "responsive" {
			qVP.Mode = qm
			hasQueryVP = true
		}
		if qwStr := strings.TrimSpace(q.Get("width")); qwStr != "" {
			if qw, qerr := strconv.Atoi(qwStr); qerr == nil && qw > 0 {
				qVP.Width = qw
				hasQueryVP = true
			}
		}
		if qhStr := strings.TrimSpace(q.Get("height")); qhStr != "" {
			if qh, qerr := strconv.Atoi(qhStr); qerr == nil && qh > 0 {
				qVP.Height = qh
				hasQueryVP = true
			}
		}
		if qdStr := strings.TrimSpace(q.Get("dpr")); qdStr != "" {
			if qd, qerr := strconv.ParseFloat(qdStr, 64); qerr == nil && !math.IsNaN(qd) && !math.IsInf(qd, 0) && qd > 0 {
				qVP.DPR = clampViewportDPR(qd)
				hasQueryVP = true
			}
		}
		if qmob := strings.TrimSpace(q.Get("mobile")); qmob != "" {
			mobVal := qmob == "1" || strings.EqualFold(qmob, "true")
			qMobPtr = &mobVal
			hasQueryVP = true
		}
		if hasQueryVP {
			vpInitErr = sess.setViewport(r.Context(), qVP, qMobPtr)
		}
	}

	initStatus, hasConn := sess.addViewer(viewer)
	viewer.enqueueControl(initStatus)
	if vpInitErr != nil {
		s.sendCDPViewerError(pod, viewer, sess, vpInitErr)
	}
	if hasConn {
		sess.opMu.Lock()
		sess.mu.Lock()
		conn := sess.cdp
		sess.mu.Unlock()
		if conn != nil {
			sess.ensureScreencastLocked(r.Context(), conn)
		}
		sess.opMu.Unlock()
	}

	// Optional initial ?port=&path= query convenience.
	if qPortStr := strings.TrimSpace(q.Get("port")); qPortStr != "" {
		if qPort, perr := strconv.Atoi(qPortStr); perr == nil {
			if nerr := sess.navigate(r.Context(), qPort, q.Get("path"), false); nerr != nil {
				s.sendCDPViewerError(pod, viewer, sess, nerr)
			}
		} else {
			viewer.enqueueControl(cdpStatusMsg{Type: "status", Status: "error", Viewport: initStatus.Viewport, Error: "invalid port"})
		}
	}

	wsCtx, wsCancel := context.WithCancel(r.Context())
	defer wsCancel()

	if pod.Encrypted && s.deps.Vault != nil {
		go func() {
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-wsCtx.Done():
					return
				case <-sess.ctx.Done():
					return
				case <-ticker.C:
					if s.isPodLocked(pod) {
						s.ClosePodPreviewTunnels(pod.ID)
						s.ClosePodCDPSessions(pod.ID)
						wsCancel()
						return
					}
				}
			}
		}()
	}
	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	type wsRead struct {
		opcode  byte
		payload []byte
		err     error
	}
	readCh := make(chan wsRead, 8)
	go func() {
		defer close(readCh)
		for {
			op, data, rerr := ws.ReadMessage()
			select {
			case readCh <- wsRead{opcode: op, payload: data, err: rerr}:
			case <-viewer.done:
				return
			}
			if rerr != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-viewer.done:
			return
		case <-wsCtx.Done():
			return
		case <-sess.ctx.Done():
			return
		case <-keepalive.C:
			if !s.previewCDP.userLoginValid(wsCtx, pod.ID, viewer.userID, viewer.authSessionID) {
				s.previewCDP.revalidate(wsCtx)
				return
			}
			_ = ws.SetWriteDeadline(time.Now().Add(cdpViewerWriteDeadline))
			_ = ws.WritePing()
		case msg, open := <-readCh:
			if !open || msg.err != nil {
				return
			}
			if msg.opcode != 0x1 {
				continue
			}
			if s.isPodLocked(pod) {
				s.ClosePodPreviewTunnels(pod.ID)
				s.ClosePodCDPSessions(pod.ID)
				return
			}
			if !s.previewCDP.userLoginValid(wsCtx, pod.ID, viewer.userID, viewer.authSessionID) {
				s.previewCDP.revalidate(wsCtx)
				return
			}
			s.handleCDPClientMessage(wsCtx, pod, sess, viewer, msg.payload)
		}
	}
}

type cdpClientMsg struct {
	Type                  string  `json:"type"`
	Port                  int     `json:"port"`
	Path                  string  `json:"path"`
	Mode                  string  `json:"mode"`
	Width                 int     `json:"width"`
	Height                int     `json:"height"`
	DPR                   float64 `json:"dpr"`
	Mobile                *bool   `json:"mobile"`
	Event                 string  `json:"event"`
	X                     float64 `json:"x"`
	Y                     float64 `json:"y"`
	Button                string  `json:"button"`
	Buttons               int     `json:"buttons"`
	ClickCount            int     `json:"clickCount"`
	DeltaX                float64 `json:"deltaX"`
	DeltaY                float64 `json:"deltaY"`
	Modifiers             int     `json:"modifiers"`
	Key                   string  `json:"key"`
	Code                  string  `json:"code"`
	Text                  string  `json:"text"`
	WindowsVirtualKeyCode int     `json:"windowsVirtualKeyCode"`
	FullPage              bool    `json:"full_page"`
}

func (s *Server) sendCDPViewerError(pod model.Pod, viewer *cdpViewer, sess *podCDPSession, err error) {
	if errors.Is(err, model.ErrPodLocked) {
		s.ClosePodPreviewTunnels(pod.ID)
		s.ClosePodCDPSessions(pod.ID)
		return
	}
	sess.mu.Lock()
	vp := sess.viewport
	port := sess.port
	path := sess.path
	curURL := sess.currentURL
	sess.mu.Unlock()

	status := "error"
	errText, code := err.Error(), ""
	if errors.Is(err, sandbox.ErrPodNotRunning) {
		status, code = "stopped", "pod_asleep"
		errText = "Pod is asleep — wake it in Ratchet to preview."
	}
	viewer.enqueueControl(cdpStatusMsg{
		Type:     "status",
		Status:   status,
		Port:     port,
		Path:     path,
		URL:      curURL,
		Viewport: vp,
		Error:    errText,
		Code:     code,
	})
}

func (s *Server) handleCDPClientMessage(ctx context.Context, pod model.Pod, sess *podCDPSession, viewer *cdpViewer, payload []byte) {
	var msg cdpClientMsg
	if err := json.Unmarshal(payload, &msg); err != nil {
		s.sendCDPViewerError(pod, viewer, sess, errors.New("invalid JSON control message"))
		return
	}

	switch msg.Type {
	case "navigate":
		if err := sess.navigate(ctx, msg.Port, msg.Path, false); err != nil {
			s.sendCDPViewerError(pod, viewer, sess, err)
		}

	case "viewport":
		if msg.Mode != "" && msg.Mode != "responsive" && msg.Mode != "fixed" {
			s.sendCDPViewerError(pod, viewer, sess, errors.New(`viewport mode must be "responsive" or "fixed"`))
			return
		}
		if (msg.Width != 0 && (msg.Width < cdpMinViewportDim || msg.Width > cdpMaxViewportDim)) ||
			(msg.Height != 0 && (msg.Height < cdpMinViewportDim || msg.Height > cdpMaxViewportDim)) {
			s.sendCDPViewerError(pod, viewer, sess, fmt.Errorf("viewport width and height must be between %d and %d", cdpMinViewportDim, cdpMaxViewportDim))
			return
		}
		vp := cdpViewportState{
			Mode:   msg.Mode,
			Width:  msg.Width,
			Height: msg.Height,
			DPR:    msg.DPR,
		}
		if err := sess.setViewport(ctx, vp, msg.Mobile); err != nil {
			s.sendCDPViewerError(pod, viewer, sess, err)
		}

	case "mouse":
		switch msg.Event {
		case "mousePressed", "mouseReleased", "mouseMoved", "mouseWheel":
		default:
			s.sendCDPViewerError(pod, viewer, sess, errors.New("unsupported mouse event"))
			return
		}
		sess.mu.Lock()
		conn := sess.cdp
		sess.mu.Unlock()
		if conn == nil {
			return
		}
		btn := msg.Button
		if btn == "" {
			if msg.Event == "mousePressed" || msg.Event == "mouseReleased" {
				btn = "left"
			} else {
				btn = "none"
			}
		}
		clicks := msg.ClickCount
		if clicks == 0 && (msg.Event == "mousePressed" || msg.Event == "mouseReleased") {
			clicks = 1
		}
		params := map[string]any{
			"type":       msg.Event,
			"x":          msg.X,
			"y":          msg.Y,
			"button":     btn,
			"buttons":    msg.Buttons,
			"clickCount": clicks,
			"deltaX":     msg.DeltaX,
			"deltaY":     msg.DeltaY,
			"modifiers":  msg.Modifiers,
		}
		if msg.Event == "mouseMoved" {
			conn.sendAsync("Input.dispatchMouseEvent", params)
		} else if err := conn.call(ctx, "Input.dispatchMouseEvent", params, nil); err != nil {
			s.sendCDPViewerError(pod, viewer, sess, err)
		}

	case "key":
		switch msg.Event {
		case "keyDown", "keyUp", "char", "rawKeyDown":
		default:
			s.sendCDPViewerError(pod, viewer, sess, errors.New("unsupported key event"))
			return
		}
		sess.mu.Lock()
		conn := sess.cdp
		sess.mu.Unlock()
		if conn == nil {
			return
		}
		params := map[string]any{
			"type":                  msg.Event,
			"key":                   msg.Key,
			"code":                  msg.Code,
			"text":                  msg.Text,
			"windowsVirtualKeyCode": msg.WindowsVirtualKeyCode,
			"nativeVirtualKeyCode":  msg.WindowsVirtualKeyCode,
			"modifiers":             msg.Modifiers,
		}
		if err := conn.call(ctx, "Input.dispatchKeyEvent", params, nil); err != nil {
			s.sendCDPViewerError(pod, viewer, sess, err)
		}

	case "reload":
		if err := sess.reload(ctx); err != nil {
			s.sendCDPViewerError(pod, viewer, sess, err)
		}

	case "back":
		if err := sess.historyStep(ctx, -1); err != nil {
			s.sendCDPViewerError(pod, viewer, sess, err)
		}

	case "forward":
		if err := sess.historyStep(ctx, 1); err != nil {
			s.sendCDPViewerError(pod, viewer, sess, err)
		}

	case "screenshot":
		res, err := sess.captureScreenshot(ctx, screenshotCaptureOpts{
			OutputPath: msg.Path,
			FullPage:   msg.FullPage,
			Wake:       false,
		})
		if err != nil {
			s.sendCDPViewerError(pod, viewer, sess, err)
			return
		}
		viewer.enqueueControl(cdpScreenshotSavedMsg{
			Type:   "screenshot_saved",
			Path:   res.Path,
			Width:  res.Width,
			Height: res.Height,
			Bytes:  res.Bytes,
		})

	case "ping":
		viewer.enqueueControl(map[string]any{"type": "pong"})

	default:
		s.sendCDPViewerError(pod, viewer, sess, fmt.Errorf("unknown message type %q", msg.Type))
	}
}

// handlePodPreviewScreenshot serves POST /api/pods/{podID}/preview/screenshot.
func (s *Server) handlePodPreviewScreenshot(w http.ResponseWriter, r *http.Request) {
	pod, u, ok := s.requirePodPreviewOwner(w, r)
	if !ok {
		return
	}
	if !s.previewCDPEnabled() {
		writeError(w, http.StatusServiceUnavailable, "CDP preview is unavailable")
		return
	}
	if s.isPodLocked(pod) {
		s.ClosePodPreviewTunnels(pod.ID)
		s.ClosePodCDPSessions(pod.ID)
		writeJSON(w, http.StatusLocked, map[string]any{"error": "Pod is locked", "code": "pod_locked"})
		return
	}

	var req struct {
		Port       int     `json:"port"`
		Path       string  `json:"path"`
		Width      int     `json:"width"`
		Height     int     `json:"height"`
		DPR        float64 `json:"dpr"`
		FullPage   bool    `json:"full_page"`
		WaitMs     int     `json:"wait_ms"`
		OutputPath string  `json:"output_path"`
	}
	if r.ContentLength != 0 && r.Body != nil {
		if err := decodeJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}

	if req.Port < 0 || req.Port > 65535 {
		writeError(w, http.StatusBadRequest, "port must be between 1 and 65535")
		return
	}
	if req.Port > 0 && s.isPodInternalCDPPort(pod, req.Port) {
		writeError(w, http.StatusBadRequest, "port cannot target the internal CDP debugging endpoint")
		return
	}
	if req.Path != "" && (!validPreviewPath(req.Path) || strings.HasPrefix(req.Path, previewReservedPrefix) || len(req.Path) > previewBookmarkMaxPathLen) {
		writeError(w, http.StatusBadRequest, "path must be an absolute path on the preview host")
		return
	}
	if (req.Width != 0 && (req.Width < cdpMinViewportDim || req.Width > cdpMaxViewportDim)) ||
		(req.Height != 0 && (req.Height < cdpMinViewportDim || req.Height > cdpMaxViewportDim)) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("width and height must be between %d and %d", cdpMinViewportDim, cdpMaxViewportDim))
		return
	}
	if req.OutputPath != "" {
		clean, err := validateScreenshotOutputPath(req.OutputPath)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.OutputPath = clean
	}

	// If no live session is active yet and port was omitted, reject before
	// allocating a session entry.
	if req.Port == 0 {
		existing := s.previewCDP.peekSession(pod.ID)
		hasPort := false
		if existing != nil {
			existing.mu.Lock()
			hasPort = existing.cdp != nil && existing.port > 0
			existing.mu.Unlock()
		}
		if !hasPort {
			writeError(w, http.StatusBadRequest, "port is required when no live preview session is active")
			return
		}
	}

	sess := s.previewCDP.getOrCreateSession(pod, u.ID, auth.SessionIDFromContext(r.Context()))
	res, err := sess.captureScreenshot(r.Context(), screenshotCaptureOpts{
		Port:       req.Port,
		Path:       req.Path,
		Width:      req.Width,
		Height:     req.Height,
		DPR:        req.DPR,
		FullPage:   req.FullPage,
		WaitMs:     req.WaitMs,
		OutputPath: req.OutputPath,
		Wake:       false,
	})
	if err != nil {
		switch {
		case errors.Is(err, model.ErrPodLocked):
			s.ClosePodPreviewTunnels(pod.ID)
			s.ClosePodCDPSessions(pod.ID)
			writeJSON(w, http.StatusLocked, map[string]any{"error": "Pod is locked", "code": "pod_locked"})
		case errors.Is(err, sandbox.ErrForeignInstance):
			writeError(w, http.StatusConflict, err.Error())
		case errors.Is(err, sandbox.ErrPodNotRunning):
			writeError(w, http.StatusServiceUnavailable, "Pod is asleep — wake it first to capture a preview screenshot.")
		case errors.Is(err, sandbox.ErrCDPBrowserNotFound):
			writeError(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, sandbox.ErrPodPortRefused):
			writeError(w, http.StatusBadGateway, "nothing is listening on that Pod port")
		case errors.Is(err, store.ErrNotFound):
			writeError(w, http.StatusNotFound, "not found")
		case strings.Contains(err.Error(), "port ") || strings.Contains(err.Error(), "path ") || strings.Contains(err.Error(), "output_path"):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusBadGateway, err.Error())
		}
		return
	}

	writeJSON(w, http.StatusOK, res)
}

// DrivePodPreview implements model.PreviewController so the show_preview bot
// tool shares the exact per-Pod live CDP session with the owner's browser UI,
// returning recent JS/page console errors, optional eval_js output, and
// optional exact-state PNG screenshots.
func (s *Server) DrivePodPreview(ctx context.Context, pod model.Pod, req model.PreviewDriveRequest) (model.PreviewDriveResult, error) {
	if s.isPodLocked(pod) {
		s.ClosePodPreviewTunnels(pod.ID)
		s.ClosePodCDPSessions(pod.ID)
		return model.PreviewDriveResult{}, model.ErrPodLocked
	}
	if !s.previewCDPEnabled() {
		return model.PreviewDriveResult{}, errors.New("live CDP preview is not available on this server")
	}
	if len(req.EvalJS) > cdpMaxEvalJSBytes {
		return model.PreviewDriveResult{}, fmt.Errorf("eval_js exceeds maximum length of %d bytes", cdpMaxEvalJSBytes)
	}
	if req.Port > 0 && s.isPodInternalCDPPort(pod, req.Port) {
		return model.PreviewDriveResult{}, errors.New("port cannot target the internal CDP debugging endpoint")
	}
	if req.ScreenshotPath != "" {
		clean, err := validateScreenshotOutputPath(req.ScreenshotPath)
		if err != nil {
			return model.PreviewDriveResult{}, err
		}
		req.ScreenshotPath = clean
	}

	sess := s.previewCDP.getOrCreateSession(pod, pod.OwnerUserID, "")
	return sess.drive(ctx, req)
}

func (s *podCDPSession) drive(ctx context.Context, req model.PreviewDriveRequest) (model.PreviewDriveResult, error) {
	if !s.beginOp() {
		return model.PreviewDriveResult{}, errCDPClosed
	}
	defer s.endOp()

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	curConn := s.cdp
	curPort := s.port
	curPath := s.path
	curVP := s.viewport
	pod := s.pod
	s.mu.Unlock()

	if s.mgr.s.isPodLocked(pod) {
		return model.PreviewDriveResult{}, model.ErrPodLocked
	}

	hasLivePage := curConn != nil && curPort > 0
	needNavigate := false
	targetPort := curPort
	targetPath := curPath

	if !hasLivePage {
		if req.Port <= 0 {
			return model.PreviewDriveResult{}, errors.New("port is required when no live CDP preview session is active")
		}
		targetPort = req.Port
		targetPath = req.Path
		if targetPath == "" {
			targetPath = "/"
		}
		if _, _, err := buildLoopbackPreviewURL(targetPort, targetPath, 0); err != nil {
			return model.PreviewDriveResult{}, err
		}
		needNavigate = true
	} else {
		if req.Port > 0 && req.Port != curPort {
			targetPort = req.Port
			targetPath = req.Path
			if targetPath == "" {
				targetPath = "/"
			}
			needNavigate = true
		} else if req.Path != "" && req.Path != curPath {
			targetPath = req.Path
			needNavigate = true
		}
		if needNavigate {
			if _, _, err := buildLoopbackPreviewURL(targetPort, targetPath, 0); err != nil {
				return model.PreviewDriveResult{}, err
			}
		}
	}

	var vpOverride *cdpViewportState
	if req.ViewportMode != "" || req.Width > 0 || req.Height > 0 {
		vp := curVP
		wasFixed := vp.Mode == "fixed"
		if req.ViewportMode != "responsive" && (req.ViewportMode == "fixed" || req.Width > 0 || req.Height > 0) {
			vp.Mode = "fixed"
			if req.DPR <= 0 {
				vp.DPR = 1
			}
		} else if req.ViewportMode == "responsive" {
			vp.Mode = "responsive"
			if wasFixed && req.Width <= 0 && req.Height <= 0 {
				// Reset fixed device emulation back to default desktop responsive
				// metrics unless explicit dimensions were supplied.
				vp.Width = cdpDefaultViewportWidth
				vp.Height = cdpDefaultViewportHeight
				vp.DPR = 1
			}
		}
		if req.Width > 0 {
			vp.Width = clampViewportDim(req.Width, cdpDefaultViewportWidth)
		}
		if req.Height > 0 {
			vp.Height = clampViewportDim(req.Height, cdpDefaultViewportHeight)
		}
		if req.DPR > 0 {
			vp.DPR = clampViewportDPR(req.DPR)
		}
		vp.Mobile = req.Mobile
		vpOverride = &vp
	}

	conn, cdpPort, err := s.ensureConnectedLocked(ctx, true)
	if err != nil {
		return model.PreviewDriveResult{}, err
	}

	nextVP := curVP
	vpChanged := false
	if vpOverride != nil {
		nextVP = *vpOverride
		nextVP.Width = clampViewportDim(nextVP.Width, cdpDefaultViewportWidth)
		nextVP.Height = clampViewportDim(nextVP.Height, cdpDefaultViewportHeight)
		nextVP.DPR = clampViewportDPR(nextVP.DPR)
		vpChanged = nextVP != curVP
	}
	if vpChanged {
		if err := applyCDPViewport(ctx, conn, nextVP); err != nil {
			return model.PreviewDriveResult{}, err
		}
		s.mu.Lock()
		s.viewport = nextVP
		casting := !s.closed && s.cdp == conn && s.screencasting && len(s.viewers) > 0
		s.mu.Unlock()
		if casting {
			_ = startCDPScreencast(ctx, conn, nextVP)
		}
	}

	if needNavigate {
		cleanPath, fullURL, err := buildLoopbackPreviewURL(targetPort, targetPath, cdpPort)
		if err != nil {
			return model.PreviewDriveResult{}, err
		}
		s.mu.Lock()
		s.consoleErrors = nil
		s.pendingNavURL = fullURL
		s.mu.Unlock()

		var navRes struct {
			FrameID   string `json:"frameId"`
			ErrorText string `json:"errorText"`
		}
		if err := conn.call(ctx, "Page.navigate", map[string]any{"url": fullURL}, &navRes); err != nil {
			s.mu.Lock()
			if s.pendingNavURL == fullURL {
				s.pendingNavURL = ""
			}
			s.mu.Unlock()
			return model.PreviewDriveResult{}, err
		}
		if navRes.FrameID != "" {
			s.mu.Lock()
			if s.mainFrameID == "" {
				s.mainFrameID = navRes.FrameID
			}
			s.mu.Unlock()
		}
		if navRes.ErrorText != "" {
			s.mu.Lock()
			if s.pendingNavURL == fullURL {
				s.pendingNavURL = ""
			}
			s.mu.Unlock()
			return model.PreviewDriveResult{}, fmt.Errorf("navigation failed: %s", navRes.ErrorText)
		}
		s.mu.Lock()
		s.port = targetPort
		s.path = cleanPath
		s.currentURL = fullURL
		s.mu.Unlock()
		s.ensureScreencastLocked(ctx, conn)
		s.broadcastStatus("live", "")
	} else if vpChanged {
		s.broadcastStatus("live", "")
	}

	if waitMS := clampWaitMs(req.WaitMS); waitMS > 0 {
		timer := time.NewTimer(time.Duration(waitMS) * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return model.PreviewDriveResult{}, ctx.Err()
		case <-s.ctx.Done():
			timer.Stop()
			if s.mgr.s.isPodLocked(pod) {
				return model.PreviewDriveResult{}, model.ErrPodLocked
			}
			return model.PreviewDriveResult{}, errCDPClosed
		}
	}

	var evalResult, evalError string
	if strings.TrimSpace(req.EvalJS) != "" {
		evalResult, evalError, err = s.evaluateJSLocked(ctx, conn, pod, req.EvalJS)
		if err != nil {
			return model.PreviewDriveResult{}, err
		}
	}

	var shotRes screenshotCaptureResult
	if req.CaptureScreenshot {
		shotRes, err = s.captureCurrentPagePNG(ctx, conn, pod, targetPort, nextVP, req.FullPage, req.ScreenshotPath)
		if err != nil {
			return model.PreviewDriveResult{}, err
		}
	}

	if s.mgr.s.isPodLocked(pod) {
		return model.PreviewDriveResult{}, model.ErrPodLocked
	}

	s.mu.Lock()
	var consoleErrs []string
	if len(s.consoleErrors) > 0 {
		consoleErrs = make([]string, len(s.consoleErrors))
		copy(consoleErrs, s.consoleErrors)
	}
	out := model.PreviewDriveResult{
		Port:             s.port,
		Path:             s.path,
		URL:              s.currentURL,
		ViewportMode:     s.viewport.Mode,
		Width:            s.viewport.Width,
		Height:           s.viewport.Height,
		ScreenshotPath:   shotRes.Path,
		ScreenshotWidth:  shotRes.Width,
		ScreenshotHeight: shotRes.Height,
		ScreenshotBytes:  shotRes.Bytes,
		ConsoleErrors:    consoleErrs,
		EvalResult:       evalResult,
		EvalError:        evalError,
	}
	s.mu.Unlock()
	return out, nil
}

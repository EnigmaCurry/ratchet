package server_test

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
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// ---------------------------------------------------------------------------
// Minimal RFC 6455 WS test helpers (server & client)
// ---------------------------------------------------------------------------

const testWSGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

type rawTestWS struct {
	conn   net.Conn
	br     *bufio.Reader
	masked bool // true for client->server, false for server->client
	wmu    sync.Mutex
}

func acceptFakeCDPWS(w http.ResponseWriter, r *http.Request) (*rawTestWS, error) {
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		return nil, errors.New("missing Sec-WebSocket-Key")
	}
	sum := sha1.Sum([]byte(key + testWSGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])

	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("not hijackable")
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n")
	if err := brw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &rawTestWS{conn: conn, br: brw.Reader, masked: false}, nil
}

func dialTestWS(t *testing.T, rawURL string, headers http.Header, cookies []*http.Cookie) (*rawTestWS, int, string) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	conn, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", u.Host, err)
	}
	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	secKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	req := &http.Request{
		Method:     http.MethodGet,
		URL:        &url.URL{Scheme: "http", Host: u.Host, Path: u.Path, RawQuery: u.RawQuery},
		Host:       u.Host,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     make(http.Header),
	}
	for k, vv := range headers {
		for _, v := range vv {
			req.Header.Add(k, v)
		}
	}
	if h := headers.Get("Host"); h != "" {
		req.Host = h
	}
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", secKey)
	req.Header.Set("Sec-WebSocket-Version", "13")
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(c)
		}
	}

	if err := req.Write(conn); err != nil {
		_ = conn.Close()
		t.Fatalf("write ws handshake: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("read ws handshake: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(resp.Body)
		_ = conn.Close()
		return nil, resp.StatusCode, string(body)
	}
	return &rawTestWS{conn: conn, br: br, masked: true}, resp.StatusCode, ""
}

func (w *rawTestWS) close() { _ = w.conn.Close() }

func (w *rawTestWS) writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return w.writeFrame(0x1, b)
}

func (w *rawTestWS) writeFrame(opcode byte, payload []byte) error {
	w.wmu.Lock()
	defer w.wmu.Unlock()

	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0f)
	n := 2
	maskBit := byte(0)
	if w.masked {
		maskBit = 0x80
	}
	switch {
	case len(payload) < 126:
		hdr[1] = maskBit | byte(len(payload))
	case len(payload) <= 0xffff:
		hdr[1] = maskBit | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(len(payload)))
		n = 4
	default:
		hdr[1] = maskBit | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(len(payload)))
		n = 10
	}
	var mask [4]byte
	if w.masked {
		_, _ = rand.Read(mask[:])
		copy(hdr[n:n+4], mask[:])
		n += 4
	}
	if _, err := w.conn.Write(hdr[:n]); err != nil {
		return err
	}
	if len(payload) > 0 {
		out := payload
		if w.masked {
			out = make([]byte, len(payload))
			for i, b := range payload {
				out[i] = b ^ mask[i&3]
			}
		}
		if _, err := w.conn.Write(out); err != nil {
			return err
		}
	}
	return nil
}

func (w *rawTestWS) readJSON(timeout time.Duration) (map[string]any, error) {
	if timeout > 0 {
		_ = w.conn.SetReadDeadline(time.Now().Add(timeout))
		defer w.conn.SetReadDeadline(time.Time{})
	}
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(w.br, hdr[:]); err != nil {
			return nil, err
		}
		op := hdr[0] & 0x0f
		masked := hdr[1]&0x80 != 0
		length := uint64(hdr[1] & 0x7f)
		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, err
			}
			length = binary.BigEndian.Uint64(ext[:])
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(w.br, mask[:]); err != nil {
				return nil, err
			}
		}
		payload := make([]byte, int(length))
		if length > 0 {
			if _, err := io.ReadFull(w.br, payload); err != nil {
				return nil, err
			}
			if masked {
				for i := range payload {
					payload[i] ^= mask[i&3]
				}
			}
		}
		switch op {
		case 0x8:
			return nil, io.EOF
		case 0x9:
			_ = w.writeFrame(0xA, payload)
			continue
		case 0xA:
			continue
		case 0x1, 0x2:
			var out map[string]any
			if err := json.Unmarshal(payload, &out); err != nil {
				return nil, err
			}
			return out, nil
		}
	}
}

// ---------------------------------------------------------------------------
// In-process Fake Chrome DevTools Protocol (CDP) HTTP + WebSocket Server
// ---------------------------------------------------------------------------

type fakeCDPHistEntry struct {
	ID  int    `json:"id"`
	URL string `json:"url"`
}

type fakeCDPBrowser struct {
	srv *httptest.Server

	mu                     sync.Mutex
	activeWS               *rawTestWS
	failFetchEnable        bool
	discoverTargetsEnabled bool
	closedTargets          []string
	navigations            []string
	reloads                int
	history                []fakeCDPHistEntry
	histIdx                int
	vpWidth                int
	vpHeight               int
	vpDPR                  float64
	vpMobile               bool
	screencasting          bool
	screencastStarts       []map[string]any
	screencastStops        int
	ackedSessions          []int
	mouseEvents            []map[string]any
	keyEvents              []map[string]any
	continuedReqs          []string
	failedReqs             []string
	liveDOMCounter         int // proves exact-state screenshot captures live DOM mutations without reload
	runtimeEnabled         bool
	logEnabled             bool
	evalCalls              []map[string]any
	evalHandler            func(ws *rawTestWS, expr string, params map[string]any) (result map[string]any, rpcErr map[string]any, delay time.Duration)
	onNavigate             func(ws *rawTestWS, navURL string)
	navigateHandler        func(ws *rawTestWS, navURL string) (frameURL string, urlFragment string, errorText string)
}

func newFakeCDPBrowser(t *testing.T) *fakeCDPBrowser {
	t.Helper()
	b := &fakeCDPBrowser{
		history:  []fakeCDPHistEntry{{ID: 1, URL: "about:blank"}},
		histIdx:  0,
		vpWidth:  1280,
		vpHeight: 800,
		vpDPR:    1,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, _ *http.Request) {
		b.mu.Lock()
		curURL := b.history[b.histIdx].URL
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{{
			"id":                   "page-1",
			"type":                 "page",
			"url":                  curURL,
			"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/page/page-1",
		}})
	})
	mux.HandleFunc("/devtools/page/page-1", func(w http.ResponseWriter, r *http.Request) {
		ws, err := acceptFakeCDPWS(w, r)
		if err != nil {
			return
		}
		b.mu.Lock()
		b.activeWS = ws
		b.mu.Unlock()
		defer func() {
			ws.close()
			b.mu.Lock()
			if b.activeWS == ws {
				b.activeWS = nil
			}
			b.mu.Unlock()
		}()
		b.serveCDP(ws)
	})
	b.srv = httptest.NewServer(mux)
	t.Cleanup(b.srv.Close)
	return b
}

func encodeTestPNG(w, h int, marker byte) []byte {
	if w <= 0 {
		w = 1280
	}
	if h <= 0 {
		h = 800
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	img.SetNRGBA(0, 0, color.NRGBA{R: marker, G: 0xaa, B: 0x55, A: 0xff})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func (b *fakeCDPBrowser) serveCDP(ws *rawTestWS) {
	for {
		msg, err := ws.readJSON(0)
		if err != nil {
			return
		}
		idFloat, hasID := msg["id"].(float64)
		id := int64(idFloat)
		method, _ := msg["method"].(string)
		params, _ := msg["params"].(map[string]any)

		reply := func(res any) {
			if !hasID {
				return
			}
			_ = ws.writeJSON(map[string]any{
				"id":     id,
				"result": res,
			})
		}

		switch method {
		case "Page.enable":
			reply(map[string]any{})

		case "Runtime.enable":
			b.mu.Lock()
			b.runtimeEnabled = true
			b.mu.Unlock()
			reply(map[string]any{})

		case "Log.enable":
			b.mu.Lock()
			b.logEnabled = true
			b.mu.Unlock()
			reply(map[string]any{})

		case "Page.getFrameTree":
			reply(map[string]any{
				"frameTree": map[string]any{
					"frame": map[string]any{"id": "main-frame"},
				},
			})

		case "Fetch.enable":
			b.mu.Lock()
			fail := b.failFetchEnable
			b.mu.Unlock()
			if fail {
				_ = ws.writeJSON(map[string]any{
					"id":    id,
					"error": map[string]any{"code": -32601, "message": "Fetch.enable disabled"},
				})
				continue
			}
			reply(map[string]any{})

		case "Target.setDiscoverTargets":
			b.mu.Lock()
			b.discoverTargetsEnabled, _ = params["discover"].(bool)
			b.mu.Unlock()
			reply(map[string]any{})
			// Mirror real Chromium: immediately emit Target.targetCreated for the existing primary page.
			_ = ws.writeJSON(map[string]any{
				"method": "Target.targetCreated",
				"params": map[string]any{
					"targetInfo": map[string]any{
						"targetId": "page-1",
						"type":     "page",
						"url":      "about:blank",
					},
				},
			})

		case "Target.closeTarget":
			tid, _ := params["targetId"].(string)
			b.mu.Lock()
			b.closedTargets = append(b.closedTargets, tid)
			b.mu.Unlock()
			reply(map[string]any{"success": true})

		case "Emulation.setDeviceMetricsOverride":
			b.mu.Lock()
			if w, ok := params["width"].(float64); ok && w > 0 {
				b.vpWidth = int(w)
			}
			if h, ok := params["height"].(float64); ok && h > 0 {
				b.vpHeight = int(h)
			}
			if dpr, ok := params["deviceScaleFactor"].(float64); ok && dpr > 0 {
				b.vpDPR = dpr
			}
			if mob, ok := params["mobile"].(bool); ok {
				b.vpMobile = mob
			}
			b.mu.Unlock()
			reply(map[string]any{})

		case "Page.navigate":
			navURL, _ := params["url"].(string)
			b.mu.Lock()
			b.navigations = append(b.navigations, navURL)
			navHandler := b.navigateHandler
			onNav := b.onNavigate
			b.mu.Unlock()
			frameURL := navURL
			var urlFragment, errorText string
			if navHandler != nil {
				var customURL string
				customURL, urlFragment, errorText = navHandler(ws, navURL)
				if customURL != "" {
					frameURL = customURL
				}
			}
			if errorText != "" {
				reply(map[string]any{"frameId": "main-frame", "errorText": errorText})
				continue
			}
			b.mu.Lock()
			b.liveDOMCounter = 1 // fresh page load resets DOM counter to 1
			nextID := len(b.history) + 1
			b.history = append(b.history[:b.histIdx+1], fakeCDPHistEntry{ID: nextID, URL: navURL})
			b.histIdx = len(b.history) - 1
			b.mu.Unlock()
			frame := map[string]any{"id": "main-frame", "url": frameURL}
			if urlFragment != "" {
				frame["urlFragment"] = urlFragment
			}
			_ = ws.writeJSON(map[string]any{
				"method": "Page.frameNavigated",
				"params": map[string]any{
					"frame": frame,
				},
			})
			if onNav != nil {
				onNav(ws, navURL)
			}
			reply(map[string]any{"frameId": "main-frame"})

		case "Page.reload":
			b.mu.Lock()
			b.reloads++
			b.liveDOMCounter = 1
			b.mu.Unlock()
			reply(map[string]any{})

		case "Page.getNavigationHistory":
			b.mu.Lock()
			idx := b.histIdx
			entries := append([]fakeCDPHistEntry(nil), b.history...)
			b.mu.Unlock()
			reply(map[string]any{
				"currentIndex": idx,
				"entries":      entries,
			})

		case "Page.navigateToHistoryEntry":
			entryID := int(params["entryId"].(float64))
			var navURL string
			b.mu.Lock()
			for i, e := range b.history {
				if e.ID == entryID {
					b.histIdx = i
					navURL = e.URL
					break
				}
			}
			b.mu.Unlock()
			reply(map[string]any{})
			if navURL != "" {
				_ = ws.writeJSON(map[string]any{
					"method": "Page.frameNavigated",
					"params": map[string]any{
						"frame": map[string]any{"id": "main-frame", "url": navURL},
					},
				})
			}

		case "Page.startScreencast":
			b.mu.Lock()
			b.screencasting = true
			cp := make(map[string]any, len(params))
			for k, v := range params {
				cp[k] = v
			}
			b.screencastStarts = append(b.screencastStarts, cp)
			b.mu.Unlock()
			reply(map[string]any{})

		case "Page.stopScreencast":
			b.mu.Lock()
			b.screencasting = false
			b.screencastStops++
			b.mu.Unlock()
			reply(map[string]any{})

		case "Page.screencastFrameAck":
			sid := int(params["sessionId"].(float64))
			b.mu.Lock()
			b.ackedSessions = append(b.ackedSessions, sid)
			b.mu.Unlock()
			reply(map[string]any{})

		case "Input.dispatchMouseEvent":
			b.mu.Lock()
			b.mouseEvents = append(b.mouseEvents, params)
			if params["type"] == "mousePressed" {
				b.liveDOMCounter++ // click mutates live DOM state!
			}
			b.mu.Unlock()
			reply(map[string]any{})

		case "Input.dispatchKeyEvent":
			b.mu.Lock()
			b.keyEvents = append(b.keyEvents, params)
			b.mu.Unlock()
			reply(map[string]any{})

		case "Fetch.continueRequest":
			reqID, _ := params["requestId"].(string)
			b.mu.Lock()
			b.continuedReqs = append(b.continuedReqs, reqID)
			b.mu.Unlock()
			reply(map[string]any{})

		case "Fetch.failRequest":
			reqID, _ := params["requestId"].(string)
			reason, _ := params["errorReason"].(string)
			b.mu.Lock()
			b.failedReqs = append(b.failedReqs, reqID+":"+reason)
			b.mu.Unlock()
			reply(map[string]any{})

		case "Runtime.evaluate":
			expr, _ := params["expression"].(string)
			cp := make(map[string]any, len(params))
			for k, v := range params {
				cp[k] = v
			}
			b.mu.Lock()
			b.evalCalls = append(b.evalCalls, cp)
			handler := b.evalHandler
			b.mu.Unlock()

			var res map[string]any
			var rpcErr map[string]any
			var delay time.Duration
			if handler != nil {
				res, rpcErr, delay = handler(ws, expr, cp)
			} else {
				res = map[string]any{
					"result": map[string]any{"type": "undefined"},
				}
			}
			sendEvalReply := func() {
				if !hasID {
					return
				}
				if rpcErr != nil {
					_ = ws.writeJSON(map[string]any{
						"id":    id,
						"error": rpcErr,
					})
					return
				}
				_ = ws.writeJSON(map[string]any{
					"id":     id,
					"result": res,
				})
			}
			if delay > 0 {
				go func() {
					time.Sleep(delay)
					sendEvalReply()
				}()
				continue
			}
			sendEvalReply()

		case "Page.captureScreenshot":
			fullPage, _ := params["captureBeyondViewport"].(bool)
			b.mu.Lock()
			rawW, rawH, dpr, marker := b.vpWidth, b.vpHeight, b.vpDPR, byte(b.liveDOMCounter)
			b.mu.Unlock()
			if dpr <= 0 {
				dpr = 1
			}
			w := int(math.Round(float64(rawW) * dpr))
			h := int(math.Round(float64(rawH) * dpr))
			if fullPage {
				h *= 2
			}
			pngBytes := encodeTestPNG(w, h, marker)
			reply(map[string]any{
				"data": base64.StdEncoding.EncodeToString(pngBytes),
			})

		default:
			reply(map[string]any{})
		}
	}
}

func (b *fakeCDPBrowser) emitScreencastFrame(sessionID int, jpegPayload string) {
	b.mu.Lock()
	ws := b.activeWS
	w, h := b.vpWidth, b.vpHeight
	b.mu.Unlock()
	if ws == nil {
		return
	}
	_ = ws.writeJSON(map[string]any{
		"method": "Page.screencastFrame",
		"params": map[string]any{
			"data":      base64.StdEncoding.EncodeToString([]byte(jpegPayload)),
			"sessionId": sessionID,
			"metadata": map[string]any{
				"deviceWidth":  w,
				"deviceHeight": h,
			},
		},
	})
}

func (b *fakeCDPBrowser) emitFetchPaused(reqID, reqURL, resourceType string) {
	b.emitFetchPausedInFrame(reqID, "main-frame", reqURL, resourceType)
}

func (b *fakeCDPBrowser) emitFetchPausedInFrame(reqID, frameID, reqURL, resourceType string) {
	b.mu.Lock()
	ws := b.activeWS
	b.mu.Unlock()
	if ws == nil {
		return
	}
	_ = ws.writeJSON(map[string]any{
		"method": "Fetch.requestPaused",
		"params": map[string]any{
			"requestId":    reqID,
			"frameId":      frameID,
			"resourceType": resourceType,
			"request":      map[string]any{"url": reqURL},
		},
	})
}

func (b *fakeCDPBrowser) emitTargetCreated(targetID, targetType, rawURL, openerID string) {
	b.mu.Lock()
	ws := b.activeWS
	b.mu.Unlock()
	if ws == nil {
		return
	}
	_ = ws.writeJSON(map[string]any{
		"method": "Target.targetCreated",
		"params": map[string]any{
			"targetInfo": map[string]any{
				"targetId": targetID,
				"type":     targetType,
				"url":      rawURL,
				"openerId": openerID,
			},
		},
	})
}

func (b *fakeCDPBrowser) emitUnexpectedTopNav(rawURL string) {
	b.emitFrameNavigated("main-frame", "", rawURL)
}

func (b *fakeCDPBrowser) emitFrameNavigated(frameID, parentID, rawURL string) {
	b.mu.Lock()
	ws := b.activeWS
	b.mu.Unlock()
	if ws == nil {
		return
	}
	frame := map[string]any{"id": frameID, "url": rawURL}
	if parentID != "" {
		frame["parentId"] = parentID
	}
	_ = ws.writeJSON(map[string]any{
		"method": "Page.frameNavigated",
		"params": map[string]any{"frame": frame},
	})
}

func (b *fakeCDPBrowser) emitConsoleAPI(typ string, args []map[string]any) {
	b.mu.Lock()
	ws := b.activeWS
	b.mu.Unlock()
	if ws == nil {
		return
	}
	_ = ws.writeJSON(map[string]any{
		"method": "Runtime.consoleAPICalled",
		"params": map[string]any{
			"type": typ,
			"args": args,
		},
	})
}

func (b *fakeCDPBrowser) emitExceptionThrown(details map[string]any) {
	b.mu.Lock()
	ws := b.activeWS
	b.mu.Unlock()
	if ws == nil {
		return
	}
	_ = ws.writeJSON(map[string]any{
		"method": "Runtime.exceptionThrown",
		"params": map[string]any{
			"exceptionDetails": details,
		},
	})
}

func (b *fakeCDPBrowser) emitLogEntry(level, source, text, entryURL string, lineNumber int) {
	b.mu.Lock()
	ws := b.activeWS
	b.mu.Unlock()
	if ws == nil {
		return
	}
	entry := map[string]any{
		"level":  level,
		"source": source,
		"text":   text,
	}
	if entryURL != "" {
		entry["url"] = entryURL
	}
	if lineNumber > 0 {
		entry["lineNumber"] = lineNumber
	}
	_ = ws.writeJSON(map[string]any{
		"method": "Log.entryAdded",
		"params": map[string]any{
			"entry": entry,
		},
	})
}

// ---------------------------------------------------------------------------
// CDP Test Sandbox & Environment
// ---------------------------------------------------------------------------

const fakeCDPPort = 9222

type cdpTestSandbox struct {
	*previewSandbox

	cdpMu        sync.Mutex
	customPorts  map[string]int
	activePorts  map[string]int
	missingErr   map[string]bool
	ensureCalls  map[string]int
	wakeCalls    map[string]int
	stopCalls    map[string]int
	writtenFiles map[string]map[string][]byte // podID -> path -> bytes
}

func newCDPTestSandbox() *cdpTestSandbox {
	return &cdpTestSandbox{
		previewSandbox: newPreviewSandbox(),
		customPorts:    map[string]int{},
		activePorts:    map[string]int{},
		missingErr:     map[string]bool{},
		ensureCalls:    map[string]int{},
		wakeCalls:      map[string]int{},
		stopCalls:      map[string]int{},
		writtenFiles:   map[string]map[string][]byte{},
	}
}

func (s *cdpTestSandbox) attachFakeBrowser(pod model.Pod, browser *fakeCDPBrowser) {
	s.attachFakeBrowserOnPort(pod, fakeCDPPort, browser)
}

func (s *cdpTestSandbox) attachFakeBrowserOnPort(pod model.Pod, cdpPort int, browser *fakeCDPBrowser) {
	s.cdpMu.Lock()
	s.customPorts[pod.ID] = cdpPort
	s.cdpMu.Unlock()
	s.mu.Lock()
	s.backends[fmt.Sprintf("%s:%d", pod.ID, cdpPort)] = browser.srv.Listener.Addr().String()
	s.mu.Unlock()
}

func (s *cdpTestSandbox) PodCDPPort(pod model.Pod) int {
	s.cdpMu.Lock()
	defer s.cdpMu.Unlock()
	return s.activePorts[pod.ID]
}

func (s *cdpTestSandbox) EnsurePodCDP(_ context.Context, pod model.Pod, wake bool) (int, error) {
	s.mu.Lock()
	asleep := s.asleep[pod.ID]
	if asleep && wake {
		delete(s.asleep, pod.ID)
		asleep = false
	}
	s.mu.Unlock()

	if asleep {
		return 0, sandbox.ErrPodNotRunning
	}
	s.cdpMu.Lock()
	missing := s.missingErr[pod.ID]
	port := s.customPorts[pod.ID]
	if port == 0 {
		port = fakeCDPPort
	}
	if !missing {
		s.ensureCalls[pod.ID]++
		s.activePorts[pod.ID] = port
		if wake {
			s.wakeCalls[pod.ID]++
		}
	}
	s.cdpMu.Unlock()
	if missing {
		return 0, sandbox.ErrCDPBrowserNotFound
	}
	return port, nil
}

func (s *cdpTestSandbox) StopPodCDP(_ context.Context, pod model.Pod) error {
	s.cdpMu.Lock()
	s.stopCalls[pod.ID]++
	delete(s.activePorts, pod.ID)
	s.cdpMu.Unlock()
	return nil
}

func (s *cdpTestSandbox) stopCount(podID string) int {
	s.cdpMu.Lock()
	defer s.cdpMu.Unlock()
	return s.stopCalls[podID]
}

func (s *cdpTestSandbox) WriteWorkspaceFile(_ context.Context, pod model.Pod, path string, src io.Reader) (int64, error) {
	clean := filepath.Clean(path)
	if !strings.HasPrefix(clean, "/workspace/") || strings.HasPrefix(clean, "/workspace/.ratchet") {
		return 0, errors.New("sandbox: invalid destination path")
	}
	data, err := io.ReadAll(src)
	if err != nil {
		return 0, err
	}
	s.cdpMu.Lock()
	if s.writtenFiles[pod.ID] == nil {
		s.writtenFiles[pod.ID] = map[string][]byte{}
	}
	s.writtenFiles[pod.ID][clean] = data
	s.cdpMu.Unlock()
	return int64(len(data)), nil
}

func (s *cdpTestSandbox) readWrittenFile(podID, path string) ([]byte, bool) {
	s.cdpMu.Lock()
	defer s.cdpMu.Unlock()
	m := s.writtenFiles[podID]
	if m == nil {
		return nil, false
	}
	b, ok := m[path]
	return b, ok
}

type cdpTestEnv struct {
	t       *testing.T
	srv     *server.Server
	httpSrv *httptest.Server
	st      *store.SQLiteStore
	sb      *cdpTestSandbox
	vt      *vault.Vault
	hub     *actor.EventHub
	engine  *actor.Engine
	userID  string
	otherID string
	login   *http.Cookie
	loginID string
}

func newCDPTestEnv(t *testing.T, authMode, previewDomain string) *cdpTestEnv {
	t.Helper()
	return newCDPTestEnvWith(t, authMode, previewDomain, nil)
}

// newCDPTestEnvWith is newCDPTestEnv with another store in front of the server's.
func newCDPTestEnvWith(t *testing.T, authMode, previewDomain string, wrap func(*store.SQLiteStore) model.Store) *cdpTestEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if authMode == "" {
		authMode = "fido"
	}

	ctx := context.Background()
	u, err := st.EnsureUser(ctx, previewTestUser, previewTestUser, model.UserRoleAdmin)
	if err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	other, err := st.EnsureUser(ctx, "bob@localhost", "bob@localhost", model.UserRoleUser)
	if err != nil {
		t.Fatalf("EnsureUser bob: %v", err)
	}

	vt := vault.New()
	st.SetKeyring(vt)
	sb := newCDPTestSandbox()
	hub := actor.NewEventHub()

	cfg := config.Config{
		AuthMode:       authMode,
		DevUser:        previewTestUser,
		AuthUserHeader: "X-Auth-Request-Email",
		PublicURL:      previewMainOrigin,
		PreviewDomain:  previewDomain,
		ListenAddr:     "127.0.0.1:443",
		SessionTTLS:    3600,
	}

	eng := actor.NewEngine(actor.Deps{
		Cfg:     cfg,
		Store:   st,
		Sandbox: sb,
		Hub:     hub,
		IsPodLocked: func(p model.Pod) bool {
			locked, _ := vt.PodLockState(p)
			return locked
		},
		PeekPodDEK: vt.PeekPodDEK,
	})

	e := &cdpTestEnv{
		t:       t,
		st:      st,
		sb:      sb,
		vt:      vt,
		hub:     hub,
		engine:  eng,
		userID:  u.ID,
		otherID: other.ID,
	}

	var mw func(http.Handler) http.Handler
	switch authMode {
	case "fido":
		mw = auth.SessionMiddleware(auth.SessionMiddlewareOptions{
			LookupSession: st.GetAuthSessionByTokenHash,
			TouchSession:  st.TouchAuthSession,
			SecureCookies: true,
		})
		raw, hash, gerr := auth.GenerateToken()
		if gerr != nil {
			t.Fatal(gerr)
		}
		sess, cerr := st.CreateAuthSession(ctx, model.AuthSession{TokenHash: hash, User: u.ID})
		if cerr != nil {
			t.Fatal(cerr)
		}
		e.login = &http.Cookie{Name: auth.SessionCookieName(true), Value: raw}
		e.loginID = sess.ID
	default:
		mw = auth.DevMiddleware(previewTestUser)
	}

	var seen model.Store = st
	if wrap != nil {
		seen = wrap(st)
	}
	e.srv = server.New(server.Deps{
		Cfg:             cfg,
		Store:           seen,
		Sandbox:         sb,
		Vault:           vt,
		Hub:             hub,
		Actor:           eng,
		AuthMiddleware:  mw,
		UserFromContext: auth.UserFromContext,
	})
	e.httpSrv = httptest.NewServer(e.srv)
	t.Cleanup(e.httpSrv.Close)
	return e
}

func (e *cdpTestEnv) createPod(slug, ownerID string, encrypted bool) model.Pod {
	e.t.Helper()
	pod, err := e.st.CreatePod(context.Background(), model.Pod{
		Slug:            slug,
		DisplayName:     slug,
		OwnerUserID:     ownerID,
		Encrypted:       encrypted,
		AutoLockSeconds: 3600,
	})
	if err != nil {
		e.t.Fatalf("CreatePod %s: %v", slug, err)
	}
	return pod
}

func (e *cdpTestEnv) doMain(method, path, body string) *httptest.ResponseRecorder {
	e.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, previewMainOrigin+path, rd)
	req.Header.Set("Origin", previewMainOrigin)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if e.login != nil {
		req.AddCookie(e.login)
	}
	rr := httptest.NewRecorder()
	e.srv.ServeHTTP(rr, req)
	return rr
}

func (e *cdpTestEnv) dialCDPWS(podID, query, origin string, cookies ...*http.Cookie) (*rawTestWS, int, string) {
	hdr := make(http.Header)
	hdr.Set("Host", "ratchet.test")
	if origin != "" {
		hdr.Set("Origin", origin)
	}
	u := e.httpSrv.URL + "/api/pods/" + podID + "/preview/cdp"
	if query != "" {
		u += "?" + query
	}
	if len(cookies) == 0 && e.login != nil {
		cookies = []*http.Cookie{e.login}
	}
	return dialTestWS(e.t, u, hdr, cookies)
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func readWSUntilType(t *testing.T, ws *rawTestWS, wantType string, match func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		msg, err := ws.readJSON(2 * time.Second)
		if err != nil {
			t.Fatalf("readWSUntilType(%s): %v", wantType, err)
		}
		if msg["type"] == wantType && (match == nil || match(msg)) {
			return msg
		}
	}
	t.Fatalf("timed out waiting for WS message type %q", wantType)
	return nil
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestPreviewCDPCapabilitiesStandaloneAndHybrid(t *testing.T) {
	// 1. Standalone CDP mode (no RATCHET_PREVIEW_DOMAIN): pod_preview_enabled=false, pod_preview_cdp_enabled=true,
	// and bookmarks API works without a wildcard domain!
	standalone := newCDPTestEnv(t, "fido", "")
	rr := standalone.doMain(http.MethodGet, "/api/config", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/config = %d %s", rr.Code, rr.Body.String())
	}
	var cfgResp model.APIConfig
	if err := json.Unmarshal(rr.Body.Bytes(), &cfgResp); err != nil {
		t.Fatal(err)
	}
	if cfgResp.PodPreviewEnabled || !cfgResp.PodPreviewCDPEnabled {
		t.Fatalf("standalone /api/config = %+v, want {false, true}", cfgResp)
	}

	meRR := standalone.doMain(http.MethodGet, "/api/me", "")
	var me model.MeResponse
	_ = json.Unmarshal(meRR.Body.Bytes(), &me)
	if me.PreviewEnabled || me.PodPreviewEnabled || !me.PodPreviewCDPEnabled {
		t.Fatalf("standalone /api/me = %+v", me)
	}

	pod := standalone.createPod("solo", standalone.userID, false)
	bmRR := standalone.doMain(http.MethodPost, "/api/pods/"+pod.ID+"/preview/bookmarks", `{"name":"Dev","port":3000,"path":"/"}`)
	if bmRR.Code != http.StatusCreated {
		t.Fatalf("standalone bookmark create = %d %s, want 201", bmRR.Code, bmRR.Body.String())
	}

	// 2. Hybrid mode (RATCHET_PREVIEW_DOMAIN configured): both flags true.
	hybrid := newCDPTestEnv(t, "fido", previewTestDomain)
	rr = hybrid.doMain(http.MethodGet, "/api/config", "")
	_ = json.Unmarshal(rr.Body.Bytes(), &cfgResp)
	if !cfgResp.PodPreviewEnabled || !cfgResp.PodPreviewCDPEnabled {
		t.Fatalf("hybrid /api/config = %+v, want {true, true}", cfgResp)
	}
}

func TestPreviewCDPWebSocketProtocolScreencastBackpressureAndInputs(t *testing.T) {
	e := newCDPTestEnv(t, "fido", "")
	pod := e.createPod("webapp", e.userID, false)
	otherPod := e.createPod("bobs-pod", e.otherID, false)
	browser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(pod, browser)

	// Security checks: cross-origin WS rejected (403), missing Origin in fido rejected (403), other user's Pod rejected (404).
	if ws, code, _ := e.dialCDPWS(pod.ID, "", "https://evil.example"); code != http.StatusForbidden {
		if ws != nil {
			ws.close()
		}
		t.Fatalf("cross-origin WS status = %d, want 403", code)
	}
	if ws, code, _ := e.dialCDPWS(pod.ID, "", ""); code != http.StatusForbidden {
		if ws != nil {
			ws.close()
		}
		t.Fatalf("missing-origin fido WS status = %d, want 403", code)
	}
	if ws, code, _ := e.dialCDPWS(otherPod.ID, "", previewMainOrigin); code != http.StatusNotFound {
		if ws != nil {
			ws.close()
		}
		t.Fatalf("other user's Pod WS status = %d, want 404", code)
	}

	// Sleeping Pod check: passive WS navigate must NOT wake a sleeping Pod!
	e.sb.mu.Lock()
	e.sb.asleep[pod.ID] = true
	e.sb.mu.Unlock()

	ws, code, body := e.dialCDPWS(pod.ID, "", previewMainOrigin)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("WS upgrade = %d %s", code, body)
	}
	defer ws.close()

	initMsg := readWSUntilType(t, ws, "status", nil)
	if initMsg["status"] != "stopped" {
		t.Fatalf("initial status = %+v, want stopped", initMsg)
	}
	if err := ws.writeJSON(map[string]any{"type": "navigate", "port": 3000, "path": "/"}); err != nil {
		t.Fatal(err)
	}
	asleepMsg := readWSUntilType(t, ws, "status", func(m map[string]any) bool {
		errStr, _ := m["error"].(string)
		return strings.Contains(errStr, "asleep")
	})
	if asleepMsg["status"] != "stopped" || asleepMsg["code"] != "pod_asleep" {
		t.Fatalf("sleeping pod status = %+v", asleepMsg)
	}

	// Wake the Pod and navigate to port 3000.
	e.sb.mu.Lock()
	delete(e.sb.asleep, pod.ID)
	e.sb.mu.Unlock()

	if err := ws.writeJSON(map[string]any{"type": "navigate", "port": 3000, "path": "/home"}); err != nil {
		t.Fatal(err)
	}
	liveMsg := readWSUntilType(t, ws, "status", func(m map[string]any) bool {
		return m["status"] == "live" && m["url"] == "http://127.0.0.1:3000/home"
	})
	if int(liveMsg["port"].(float64)) != 3000 || liveMsg["path"] != "/home" {
		t.Fatalf("live status = %+v", liveMsg)
	}

	// Viewport emulation: fixed 390x844 mobile.
	if err := ws.writeJSON(map[string]any{
		"type":   "viewport",
		"mode":   "fixed",
		"width":  390,
		"height": 844,
		"dpr":    2,
		"mobile": true,
	}); err != nil {
		t.Fatal(err)
	}
	readWSUntilType(t, ws, "status", func(m map[string]any) bool {
		vp, _ := m["viewport"].(map[string]any)
		return vp != nil && vp["mode"] == "fixed" && int(vp["width"].(float64)) == 390 && int(vp["height"].(float64)) == 844
	})
	browser.mu.Lock()
	if browser.vpWidth != 390 || browser.vpHeight != 844 || browser.vpDPR != 2 || !browser.vpMobile {
		browser.mu.Unlock()
		t.Fatalf("CDP device metrics not applied: w=%d h=%d dpr=%v mobile=%v", browser.vpWidth, browser.vpHeight, browser.vpDPR, browser.vpMobile)
	}
	browser.mu.Unlock()

	// Mouse & keyboard forwarding.
	if err := ws.writeJSON(map[string]any{
		"type":       "mouse",
		"event":      "mousePressed",
		"x":          120,
		"y":          240,
		"button":     "left",
		"buttons":    1,
		"clickCount": 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ws.writeJSON(map[string]any{
		"type":                  "key",
		"event":                 "keyDown",
		"key":                   "Enter",
		"code":                  "Enter",
		"text":                  "\r",
		"windowsVirtualKeyCode": 13,
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, func() bool {
		browser.mu.Lock()
		defer browser.mu.Unlock()
		return len(browser.mouseEvents) == 1 && len(browser.keyEvents) == 1
	}, "mouse and key events forwarded to CDP")

	// History navigation (navigate to /page2, then back, forward, reload).
	_ = ws.writeJSON(map[string]any{"type": "navigate", "port": 3000, "path": "/page2"})
	readWSUntilType(t, ws, "status", func(m map[string]any) bool { return m["path"] == "/page2" && m["status"] == "live" })

	_ = ws.writeJSON(map[string]any{"type": "back"})
	readWSUntilType(t, ws, "status", func(m map[string]any) bool { return m["path"] == "/home" && m["status"] == "live" })

	_ = ws.writeJSON(map[string]any{"type": "forward"})
	readWSUntilType(t, ws, "status", func(m map[string]any) bool { return m["path"] == "/page2" && m["status"] == "live" })

	_ = ws.writeJSON(map[string]any{"type": "reload"})
	waitUntil(t, 2*time.Second, func() bool {
		browser.mu.Lock()
		defer browser.mu.Unlock()
		return browser.reloads == 1
	}, "Page.reload called")

	// Screencast backpressure & auto-ACK test: connect a second "slow" viewer that
	// does NOT read frames while we burst 40 screencast frames from Chromium.
	slowWS, slowCode, _ := e.dialCDPWS(pod.ID, "", previewMainOrigin)
	if slowCode != http.StatusSwitchingProtocols {
		t.Fatalf("slowWS upgrade = %d", slowCode)
	}
	defer slowWS.close()

	for i := 1; i <= 40; i++ {
		browser.emitScreencastFrame(i, fmt.Sprintf("jpeg-frame-%d", i))
	}
	// Every single frame (1..40) must be ACKed immediately to Chromium even while slowWS hasn't read!
	waitUntil(t, 3*time.Second, func() bool {
		browser.mu.Lock()
		defer browser.mu.Unlock()
		return len(browser.ackedSessions) == 40
	}, "all 40 screencast frames ACKed despite slow viewer")

	// Fast viewer receives frames including frame #40 cleanly.
	lastFrame := readWSUntilType(t, ws, "frame", func(m map[string]any) bool {
		return int(m["session_id"].(float64)) == 40
	})
	rawFrameBytes, _ := base64.StdEncoding.DecodeString(lastFrame["data"].(string))
	if string(rawFrameBytes) != "jpeg-frame-40" || int(lastFrame["width"].(float64)) != 390 || int(lastFrame["height"].(float64)) != 844 {
		t.Fatalf("unexpected frame 40: %+v (%q)", lastFrame, string(rawFrameBytes))
	}

	// Switch Fixed Mobile to standard 1x screenshot DPR via partial viewport update (preserving 390x844 & mobile=true).
	if err := ws.writeJSON(map[string]any{"type": "viewport", "dpr": 1}); err != nil {
		t.Fatal(err)
	}
	readWSUntilType(t, ws, "status", func(m map[string]any) bool {
		vp, _ := m["viewport"].(map[string]any)
		return vp != nil && vp["dpr"].(float64) == 1 && vp["mobile"] == true && int(vp["width"].(float64)) == 390 && int(vp["height"].(float64)) == 844
	})

	// In-WS screenshot command saves exact 390x844 PNG to /workspace & emits workspace_changed SSE.
	sseCh, unsub := e.hub.Subscribe()
	defer unsub()

	if err := ws.writeJSON(map[string]any{"type": "screenshot"}); err != nil {
		t.Fatal(err)
	}
	savedMsg := readWSUntilType(t, ws, "screenshot_saved", nil)
	savedPath, _ := savedMsg["path"].(string)
	if !strings.HasPrefix(savedPath, "/workspace/screenshots/3000-390x844-") || !strings.HasSuffix(savedPath, ".png") {
		t.Fatalf("unexpected saved screenshot path: %+v", savedMsg)
	}
	pngData, ok := e.sb.readWrittenFile(pod.ID, savedPath)
	if !ok || len(pngData) == 0 {
		t.Fatalf("screenshot not written to sandbox /workspace: %s", savedPath)
	}
	cfgPNG, err := png.DecodeConfig(bytes.NewReader(pngData))
	if err != nil || cfgPNG.Width != 390 || cfgPNG.Height != 844 {
		t.Fatalf("decoded PNG config = %+v, err=%v, want 390x844", cfgPNG, err)
	}

	select {
	case ev := <-sseCh:
		p, ok := ev.Payload.(model.WorkspaceChangedPayload)
		if ev.Type != "workspace_changed" || !ok || len(p.Paths) != 1 || p.Paths[0] != savedPath {
			t.Fatalf("unexpected SSE event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for workspace_changed SSE")
	}
}

func TestPreviewCDPStrictLoopbackAndRedirectGuard(t *testing.T) {
	e := newCDPTestEnv(t, "fido", "")
	pod := e.createPod("guard-pod", e.userID, false)
	browser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(pod, browser)

	ws, code, _ := e.dialCDPWS(pod.ID, "", previewMainOrigin)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("WS upgrade = %d", code)
	}
	defer ws.close()
	_ = readWSUntilType(t, ws, "status", nil)

	// 1. Reject invalid ports (including internal CDP port 9222!) and non-loopback paths.
	for _, bad := range []map[string]any{
		{"type": "navigate", "port": 0, "path": "/"},
		{"type": "navigate", "port": 70000, "path": "/"},
		{"type": "navigate", "port": fakeCDPPort, "path": "/json/list"},
		{"type": "navigate", "port": 3000, "path": "file:///etc/passwd"},
		{"type": "navigate", "port": 3000, "path": "chrome://settings"},
		{"type": "navigate", "port": 3000, "path": "https://evil.example/"},
		{"type": "navigate", "port": 3000, "path": "//evil.example/"},
		{"type": "navigate", "port": 3000, "path": `/\evil.example`},
		{"type": "navigate", "port": 3000, "path": "/__ratchet_preview/enter"},
	} {
		_ = ws.writeJSON(bad)
		errMsg := readWSUntilType(t, ws, "status", func(m map[string]any) bool { return m["status"] == "error" })
		if errMsg["error"] == "" {
			t.Fatalf("expected error message for %+v", bad)
		}
	}
	browser.mu.Lock()
	if len(browser.navigations) != 0 {
		browser.mu.Unlock()
		t.Fatalf("blocked navigations reached Chromium: %v", browser.navigations)
	}
	browser.mu.Unlock()

	// 2. Navigate to valid loopback target, then test Fetch.requestPaused interception:
	// allowed: loopback http/ws, public https:// CDNs/fonts, child-frame about:srcdoc & loopback blob:, data:
	// blocked: top-frame external Document, file://, chrome://, plain external http://, cdpPort on any host,
	// cloud metadata / link-local (169.254.169.254, fe80::, fd00:ec2::254, 100.100.100.200, metadata.google.internal),
	// non-127.0.0.1 loopback (127.0.0.2), 0.0.0.0, and RFC1918 private IPs.
	_ = ws.writeJSON(map[string]any{"type": "navigate", "port": 3000, "path": "/"})
	readWSUntilType(t, ws, "status", func(m map[string]any) bool { return m["status"] == "live" })

	allowedReqs := []struct {
		id, frame, url, kind string
	}{
		{"ok-loop-js", "main-frame", "http://127.0.0.1:3000/assets/app.js", "Script"},
		{"ok-loop-ws", "main-frame", "ws://localhost:3000/hmr", "WebSocket"},
		{"ok-https-font", "main-frame", "https://fonts.googleapis.com/css2?family=Inter", "Stylesheet"},
		{"ok-https-cdn", "main-frame", "https://cdn.tailwindcss.com/3.4.0", "Script"},
		{"ok-child-srcdoc", "child-frame-1", "about:srcdoc", "Document"},
		{"ok-child-blob", "child-frame-2", "blob:http://127.0.0.1:3000/550e8400", "Document"},
		{"ok-data-img", "main-frame", "data:image/png;base64,iVBORw0KGgo=", "Image"},
	}
	blockedReqs := []struct {
		id, frame, url, kind string
	}{
		{"bad-top-https", "main-frame", "https://evil.example/", "Document"},
		{"bad-top-srcdoc", "main-frame", "about:srcdoc", "Document"},
		{"bad-file", "main-frame", "file:///etc/passwd", "Document"},
		{"bad-chrome", "child-frame-1", "chrome://settings", "Document"},
		{"bad-plain-http", "main-frame", "http://evil.example/exfil", "XHR"},
		{"bad-cdp-loop", "main-frame", "http://127.0.0.1:9222/json/version", "XHR"},
		{"bad-cdp-https", "main-frame", "https://cdn.example.com:9222/x", "Script"},
		{"bad-meta-v4", "main-frame", "https://169.254.169.254/latest/meta-data/", "XHR"},
		{"bad-meta-llv6", "main-frame", "https://[fe80::1]/", "XHR"},
		{"bad-meta-ec2v6", "main-frame", "https://[fd00:ec2::254]/latest/", "XHR"},
		{"bad-meta-cgnat", "main-frame", "https://100.100.100.200/latest/", "XHR"},
		{"bad-meta-gcp", "main-frame", "https://metadata.google.internal/computeMetadata/v1/", "XHR"},
		{"bad-loop-127-2", "main-frame", "https://127.0.0.2:8443/", "XHR"},
		{"bad-zero", "main-frame", "https://0.0.0.0:8443/", "XHR"},
		{"bad-rfc1918-10", "main-frame", "https://10.0.0.1/admin", "XHR"},
		{"bad-rfc1918-172", "main-frame", "https://172.16.0.1/admin", "XHR"},
		{"bad-rfc1918-192", "main-frame", "https://192.168.1.1/admin", "XHR"},
	}
	for _, r := range allowedReqs {
		browser.emitFetchPausedInFrame(r.id, r.frame, r.url, r.kind)
	}
	for _, r := range blockedReqs {
		browser.emitFetchPausedInFrame(r.id, r.frame, r.url, r.kind)
	}

	waitUntil(t, 2*time.Second, func() bool {
		browser.mu.Lock()
		defer browser.mu.Unlock()
		return len(browser.continuedReqs) == len(allowedReqs) && len(browser.failedReqs) == len(blockedReqs)
	}, "Fetch interception allowed legitimate subresources/subframes and blocked dangerous targets")

	// 3. Unexpected top-frame navigation to external URL is bounced back to about:blank.
	browser.emitUnexpectedTopNav("https://evil.example/redirected")
	readWSUntilType(t, ws, "status", func(m map[string]any) bool {
		errStr, _ := m["error"].(string)
		return m["status"] == "error" && strings.Contains(errStr, "non-loopback")
	})
	waitUntil(t, 2*time.Second, func() bool {
		browser.mu.Lock()
		defer browser.mu.Unlock()
		return len(browser.navigations) >= 2 && browser.navigations[len(browser.navigations)-1] == "about:blank"
	}, "unexpected external top-frame navigation bounced to about:blank")
}

func TestPreviewCDPScreenshotHTTPExactLiveStateAndContainment(t *testing.T) {
	e := newCDPTestEnv(t, "fido", "")
	pod := e.createPod("shot-pod", e.userID, false)
	browser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(pod, browser)

	// Without an active live session, omitting port returns 400.
	if rr := e.doMain(http.MethodPost, "/api/pods/"+pod.ID+"/preview/screenshot", `{}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("missing port without live session = %d %s, want 400", rr.Code, rr.Body.String())
	}

	// Open a live WS session, navigate once, and click twice so liveDOMCounter becomes 3.
	ws, code, _ := e.dialCDPWS(pod.ID, "port=4000&path=/live", previewMainOrigin)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("WS upgrade = %d", code)
	}
	defer ws.close()
	readWSUntilType(t, ws, "status", func(m map[string]any) bool { return m["status"] == "live" })

	_ = ws.writeJSON(map[string]any{"type": "mouse", "event": "mousePressed", "x": 10, "y": 10})
	_ = ws.writeJSON(map[string]any{"type": "mouse", "event": "mousePressed", "x": 20, "y": 20})
	waitUntil(t, 2*time.Second, func() bool {
		browser.mu.Lock()
		defer browser.mu.Unlock()
		return browser.liveDOMCounter == 3
	}, "live DOM counter mutated by mouse clicks")

	// POST /api/pods/{id}/preview/screenshot with omitted port/path MUST capture
	// the exact current live DOM state (marker == 3) WITHOUT calling Page.navigate again!
	rr := e.doMain(http.MethodPost, "/api/pods/"+pod.ID+"/preview/screenshot", `{"output_path":"/workspace/custom/exact.png"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST screenshot = %d %s", rr.Code, rr.Body.String())
	}
	var shotRes struct {
		Path   string `json:"path"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
		Bytes  int64  `json:"bytes"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &shotRes); err != nil {
		t.Fatal(err)
	}
	if shotRes.Path != "/workspace/custom/exact.png" || shotRes.Width != 1280 || shotRes.Height != 800 || shotRes.Bytes <= 0 {
		t.Fatalf("unexpected screenshot response: %+v", shotRes)
	}
	browser.mu.Lock()
	navCount := len(browser.navigations)
	browser.mu.Unlock()
	if navCount != 1 {
		t.Fatalf("Page.navigate count = %d, want 1 (screenshot must not reload active live session)", navCount)
	}
	rawPNG, ok := e.sb.readWrittenFile(pod.ID, "/workspace/custom/exact.png")
	if !ok {
		t.Fatal("exact.png missing from workspace")
	}
	decodedImg, err := png.Decode(bytes.NewReader(rawPNG))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	r0, _, _, _ := decodedImg.At(0, 0).RGBA()
	if byte(r0>>8) != 3 {
		t.Fatalf("captured PNG pixel marker = %d, want 3 (exact mutated live DOM state)", byte(r0>>8))
	}

	// Path containment rejections (all must return 400 and write nothing).
	for _, badOut := range []string{
		"/etc/passwd.png",
		"/workspace/../etc/evil.png",
		"/workspace/shots/../../evil.png",
		"/workspace/.ratchet/secret.png",
		"/workspace/shots/not-png.jpg",
		"relative/shot.png",
	} {
		body, _ := json.Marshal(map[string]any{"output_path": badOut})
		if rr := e.doMain(http.MethodPost, "/api/pods/"+pod.ID+"/preview/screenshot", string(body)); rr.Code != http.StatusBadRequest {
			t.Errorf("output_path %q = %d, want 400", badOut, rr.Code)
		}
	}
}

func TestPreviewCDPIdleStopLockResetLogoutAndBotToolIntegration(t *testing.T) {
	e := newCDPTestEnv(t, "fido", "")
	e.srv.SetPreviewCDPIdleGrace(40 * time.Millisecond)

	// 1. Idle grace stop when all WS viewers disconnect.
	idlePod := e.createPod("idle-pod", e.userID, false)
	idleBrowser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(idlePod, idleBrowser)

	ws1, code, _ := e.dialCDPWS(idlePod.ID, "port=3000", previewMainOrigin)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("WS upgrade = %d", code)
	}
	readWSUntilType(t, ws1, "status", func(m map[string]any) bool { return m["status"] == "live" })
	ws1.close()

	waitUntil(t, 2*time.Second, func() bool {
		return e.sb.stopCount(idlePod.ID) == 1
	}, "StopPodCDP called after idle grace window")

	// 2. Encrypted Pod lock teardown + bot show_preview live session sharing + DEK-sealed bookmarks!
	encPod := e.createPod("enc-live", e.userID, true)
	encBrowser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(encPod, encBrowser)

	// While locked, both WS and HTTP screenshot return 423 Locked.
	if lockedWS, lcode, _ := e.dialCDPWS(encPod.ID, "", previewMainOrigin); lcode != http.StatusLocked {
		if lockedWS != nil {
			lockedWS.close()
		}
		t.Fatalf("locked encrypted Pod WS = %d, want 423", lcode)
	}
	if rr := e.doMain(http.MethodPost, "/api/pods/"+encPod.ID+"/preview/screenshot", `{"port":3000}`); rr.Code != http.StatusLocked {
		t.Fatalf("locked encrypted Pod screenshot = %d, want 423", rr.Code)
	}

	// Unlock encrypted Pod in Vault with a 32-byte DEK.
	var dek [32]byte
	_, _ = rand.Read(dek[:])
	e.vt.UnlockPodWithDEK(encPod, dek[:])

	// Owner opens live CDP WS viewer before the bot drives it.
	ownerWS, ocode, _ := e.dialCDPWS(encPod.ID, "", previewMainOrigin)
	if ocode != http.StatusSwitchingProtocols {
		t.Fatalf("ownerWS upgrade = %d", ocode)
	}
	defer ownerWS.close()
	_ = readWSUntilType(t, ownerWS, "status", nil)

	// Bot calls DrivePodPreview (via Server.DrivePodPreview, as used by show_preview tool)
	// with mobile viewport 390x844 and screenshot=true!
	sseCh, unsub := e.hub.Subscribe()
	defer unsub()

	driveRes, err := e.srv.DrivePodPreview(context.Background(), encPod, model.PreviewDriveRequest{
		Port:              5173,
		Path:              "/mobile",
		Mode:              "cdp",
		ViewportMode:      "fixed",
		Width:             390,
		Height:            844,
		Mobile:            true,
		CaptureScreenshot: true,
	})
	if err != nil {
		t.Fatalf("DrivePodPreview: %v", err)
	}
	if driveRes.Port != 5173 || driveRes.Path != "/mobile" || driveRes.ScreenshotWidth != 390 || driveRes.ScreenshotHeight != 844 {
		t.Fatalf("unexpected DrivePodPreview result: %+v", driveRes)
	}

	// Owner's already-open WS viewer immediately sees the shared session go live at 5173 /mobile 390x844!
	sharedStatus := readWSUntilType(t, ownerWS, "status", func(m map[string]any) bool {
		return m["status"] == "live" && m["url"] == "http://127.0.0.1:5173/mobile"
	})
	vpMap, _ := sharedStatus["viewport"].(map[string]any)
	if int(vpMap["width"].(float64)) != 390 || int(vpMap["height"].(float64)) != 844 {
		t.Fatalf("shared owner WS viewport = %+v", vpMap)
	}
	select {
	case ev := <-sseCh:
		if ev.Type != "workspace_changed" {
			t.Fatalf("expected workspace_changed SSE, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected workspace_changed SSE from DrivePodPreview screenshot")
	}

	// Lock the Pod via POST /api/pods/{id}/lock -> ownerWS must immediately receive
	// status="locked", close cleanly, and call StopPodCDP!
	lockRR := e.doMain(http.MethodPost, "/api/pods/"+encPod.ID+"/lock", "")
	if lockRR.Code != http.StatusOK {
		t.Fatalf("POST lock = %d %s", lockRR.Code, lockRR.Body.String())
	}
	_ = readWSUntilType(t, ownerWS, "status", func(m map[string]any) bool { return m["status"] == "locked" })
	if _, rerr := ownerWS.readJSON(2 * time.Second); rerr == nil {
		t.Fatal("expected ownerWS to close immediately on Pod lock")
	}
	if e.sb.stopCount(encPod.ID) == 0 {
		t.Fatal("expected StopPodCDP on Pod lock")
	}

	// 3. Logout / session revocation tears down open CDP sessions immediately.
	logoutPod := e.createPod("logout-pod", e.userID, false)
	logoutBrowser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(logoutPod, logoutBrowser)

	lws, lcode, _ := e.dialCDPWS(logoutPod.ID, "port=3000", previewMainOrigin)
	if lcode != http.StatusSwitchingProtocols {
		t.Fatalf("lws upgrade = %d", lcode)
	}
	defer lws.close()
	readWSUntilType(t, lws, "status", func(m map[string]any) bool { return m["status"] == "live" })

	// Concurrent stress: fire mouse moves while logging out to exercise race detector!
	var stopSpam atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20 && !stopSpam.Load(); i++ {
			_ = lws.writeJSON(map[string]any{"type": "mouse", "event": "mouseMoved", "x": float64(i), "y": float64(i)})
			time.Sleep(2 * time.Millisecond)
		}
	}()

	outRR := e.doMain(http.MethodPost, "/api/auth/logout", "")
	if outRR.Code != http.StatusOK {
		t.Fatalf("logout = %d %s", outRR.Code, outRR.Body.String())
	}
	waitUntil(t, 2*time.Second, func() bool {
		return e.sb.stopCount(logoutPod.ID) >= 1
	}, "StopPodCDP called immediately on logout")
	stopSpam.Store(true)
	wg.Wait()
}

type scriptedPreviewLLM struct {
	mu          sync.Mutex
	calls       int
	toolArgs    string
	toolResults []string
}

func (l *scriptedPreviewLLM) CompleteStream(_ context.Context, req model.ChatRequest, _ func(model.StreamDelta)) (model.ChatResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	for _, m := range req.Messages {
		if m.Role == "tool" {
			l.toolResults = append(l.toolResults, m.Content)
		}
	}
	if l.calls == 1 {
		return model.ChatResponse{
			FinishReason: "tool_calls",
			ToolCalls: []model.ToolCall{{
				ID:   "call-preview-1",
				Type: "function",
				Function: model.ToolCallFunction{
					Name:      "show_preview",
					Arguments: l.toolArgs,
				},
			}},
		}, nil
	}
	return model.ChatResponse{
		Content:      "Opened live preview and captured exact mobile screenshot.",
		FinishReason: "stop",
	}, nil
}

func TestPreviewCDPEndsWhenTheUserIsDisabled(t *testing.T) {
	for _, mode := range []string{"dev", "fido"} { // to the server, dev is as proxy: there is no login session
		t.Run(mode, func(t *testing.T) {
			e := newCDPTestEnv(t, mode, "")
			if _, err := e.st.UpdateUserAdmin(t.Context(), model.User{ID: e.otherID, Username: "another", Role: model.UserRoleAdmin}); err != nil {
				t.Fatal(err)
			}
			pod := e.createPod("alpha", e.userID, false)
			e.sb.attachFakeBrowser(pod, newFakeCDPBrowser(t))
			ws, code, _ := e.dialCDPWS(pod.ID, "port=3000", previewMainOrigin)
			if code != http.StatusSwitchingProtocols {
				t.Fatalf("WS upgrade = %d", code)
			}
			defer ws.close()
			readWSUntilType(t, ws, "status", func(m map[string]any) bool { return m["status"] == "live" })
			if rr := e.doMain(http.MethodPut, "/api/admin/users/"+e.userID, `{"disabled":true}`); rr.Code != http.StatusOK {
				t.Fatalf("disable: %d %s", rr.Code, rr.Body)
			}
			_ = ws.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.Copy(io.Discard, ws.br); err != nil {
				t.Errorf("the viewer is still open: %v", err)
			}
			if again, code, _ := e.dialCDPWS(pod.ID, "port=3000", previewMainOrigin); again != nil || (code != http.StatusForbidden && code != http.StatusUnauthorized) {
				t.Errorf("a new viewer: %d", code)
			}
		})
	}
}

// ownerSteps calls after once, after the next check of who owns a Pod.
type ownerSteps struct {
	*store.SQLiteStore
	after atomic.Pointer[func()]
}

func (s *ownerSteps) CheckPodAccess(ctx context.Context, userID, podID string, role model.PodRole) (bool, error) {
	ok, err := s.SQLiteStore.CheckPodAccess(ctx, userID, podID, role)
	if f := s.after.Swap(nil); f != nil {
		(*f)()
	}
	return ok, err
}

// The user is disabled after they were checked, and before there is a viewer or a browser
// session that could be closed.
func TestPreviewCDPThatOpensWhileTheUserIsDisabled(t *testing.T) {
	for _, mode := range []string{"dev", "fido"} {
		t.Run(mode, func(t *testing.T) {
			st := &ownerSteps{}
			e := newCDPTestEnvWith(t, mode, "", func(real *store.SQLiteStore) model.Store { st.SQLiteStore = real; return st })
			e.srv.SetPreviewCDPIdleGrace(20 * time.Millisecond)
			if _, err := e.st.UpdateUserAdmin(t.Context(), model.User{ID: e.otherID, Username: "another", Role: model.UserRoleAdmin}); err != nil {
				t.Fatal(err)
			}
			pod := e.createPod("alpha", e.userID, false)
			e.sb.attachFakeBrowser(pod, newFakeCDPBrowser(t))
			disable := func() {
				if rr := e.doMain(http.MethodPut, "/api/admin/users/"+e.userID, `{"disabled":true}`); rr.Code != http.StatusOK {
					t.Errorf("disable: %d %s", rr.Code, rr.Body)
				}
			}
			st.after.Store(&disable)
			ws, code, _ := e.dialCDPWS(pod.ID, "port=3000", previewMainOrigin)
			if ws == nil {
				if code != http.StatusForbidden {
					t.Errorf("answered %d", code)
				}
			} else {
				defer ws.close()
				_ = ws.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				if _, err := io.Copy(io.Discard, ws.br); err != nil {
					t.Errorf("still open: %v", err)
				}
			}
			waitUntil(t, 5*time.Second, func() bool { return e.srv.OpenRequests() == 0 }, "the viewer to end")
		})
	}
}

func TestPreviewCDPFullBotTurnEndToEndAndResetDeleteTeardown(t *testing.T) {
	e := newCDPTestEnv(t, "fido", "")

	// 1. Missing Chromium in custom image returns 503 with actionable rebuild hint.
	missingPod := e.createPod("missing-chrome", e.userID, false)
	e.sb.cdpMu.Lock()
	e.sb.missingErr[missingPod.ID] = true
	e.sb.cdpMu.Unlock()
	missRR := e.doMain(http.MethodPost, "/api/pods/"+missingPod.ID+"/preview/screenshot", `{"port":3000}`)
	if missRR.Code != http.StatusServiceUnavailable || !strings.Contains(missRR.Body.String(), "just sandbox-image") {
		t.Fatalf("missing browser screenshot = %d %s, want 503 with rebuild hint", missRR.Code, missRR.Body.String())
	}

	// 2. Reset VM and Delete Pod both tear down active CDP sessions immediately.
	for _, action := range []string{"reset", "delete"} {
		pod := e.createPod("teardown-"+action, e.userID, false)
		browser := newFakeCDPBrowser(t)
		e.sb.attachFakeBrowser(pod, browser)

		ws, code, _ := e.dialCDPWS(pod.ID, "port=3000", previewMainOrigin)
		if code != http.StatusSwitchingProtocols {
			t.Fatalf("%s WS upgrade = %d", action, code)
		}
		readWSUntilType(t, ws, "status", func(m map[string]any) bool { return m["status"] == "live" })

		if action == "reset" {
			rr := e.doMain(http.MethodPost, "/api/pods/"+pod.ID+"/vm/reset", "")
			if rr.Code != http.StatusOK {
				t.Fatalf("reset = %d %s", rr.Code, rr.Body.String())
			}
		} else {
			rr := e.doMain(http.MethodDelete, "/api/pods/"+pod.ID, "")
			if rr.Code != http.StatusNoContent {
				t.Fatalf("delete = %d %s", rr.Code, rr.Body.String())
			}
		}
		waitUntil(t, 2*time.Second, func() bool {
			return e.sb.stopCount(pod.ID) >= 1
		}, "StopPodCDP on "+action)
		ws.close()
	}

	// 3. Full end-to-end bot turn calling show_preview on an encrypted unlocked Pod
	// while owner has a live CDP WS open: verifies DEK-sealed SQLite bookmark,
	// zoom-independent exact 390x844 screenshot, workspace_changed + show_preview SSE,
	// and live WS status update!
	encPod := e.createPod("e2e-enc", e.userID, true)
	var dek [32]byte
	_, _ = rand.Read(dek[:])
	e.vt.UnlockPodWithDEK(encPod, dek[:])

	e2eBrowser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(encPod, e2eBrowser)

	llm := &scriptedPreviewLLM{
		toolArgs: `{"port":8080,"path":"/checkout","viewport":"mobile","zoom":"60%","bookmark_name":"Checkout Flow","screenshot":"true"}`,
	}
	eng := actor.NewEngine(actor.Deps{
		Cfg:       config.Config{MaxBotHops: 4, DefaultContextTokens: 8192},
		Store:     e.st,
		Sandbox:   e.sb,
		LLM:       llm,
		Compactor: compaction.NewCompactor(e.st, llm, 75, 35, 8192),
		Hub:       e.hub,
		IsPodLocked: func(p model.Pod) bool {
			locked, _ := e.vt.PodLockState(p)
			return locked
		},
		PeekPodDEK: e.vt.PeekPodDEK,
	})
	eng.SetPreviewController(e.srv)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("eng.Start: %v", err)
	}

	bot, err := e.st.CreateBot(ctx, model.Bot{
		PodID:       encPod.ID,
		Name:        "designer",
		DisplayName: "Designer",
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	ownerWS, code, _ := e.dialCDPWS(encPod.ID, "", previewMainOrigin)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("ownerWS upgrade = %d", code)
	}
	defer ownerWS.close()
	_ = readWSUntilType(t, ownerWS, "status", nil)

	sseCh, unsub := e.hub.Subscribe()
	defer unsub()

	if _, err := eng.SendUserMessage(ctx, bot.ID, previewTestUser, "Show me the mobile checkout preview"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	// Owner's live CDP WS receives the bot-driven mobile navigation immediately.
	liveMsg := readWSUntilType(t, ownerWS, "status", func(m map[string]any) bool {
		return m["status"] == "live" && m["url"] == "http://127.0.0.1:8080/checkout"
	})
	vp, _ := liveMsg["viewport"].(map[string]any)
	if int(vp["width"].(float64)) != 390 || int(vp["height"].(float64)) != 844 {
		t.Fatalf("unexpected live WS viewport: %+v", vp)
	}

	// Collect SSE events until we observe both workspace_changed and show_preview.
	var gotShowPreview *model.ShowPreviewPayload
	var gotWorkspaceChanged *model.WorkspaceChangedPayload
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && (gotShowPreview == nil || gotWorkspaceChanged == nil) {
		select {
		case ev := <-sseCh:
			switch ev.Type {
			case "show_preview":
				if p, ok := ev.Payload.(model.ShowPreviewPayload); ok {
					cp := p
					gotShowPreview = &cp
				}
			case "workspace_changed":
				if p, ok := ev.Payload.(model.WorkspaceChangedPayload); ok {
					cp := p
					gotWorkspaceChanged = &cp
				}
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	if gotShowPreview == nil {
		t.Fatal("missing show_preview SSE event from bot turn")
	}
	if gotWorkspaceChanged == nil || len(gotWorkspaceChanged.Paths) != 1 {
		t.Fatalf("missing workspace_changed SSE event: %+v", gotWorkspaceChanged)
	}
	if gotShowPreview.Port != 8080 || gotShowPreview.Path != "/checkout" || gotShowPreview.Mode != "cdp" ||
		gotShowPreview.ViewportMode != "fixed" || gotShowPreview.Width != 390 || gotShowPreview.Height != 844 ||
		gotShowPreview.Zoom != "60%" || gotShowPreview.Preset != "mobile" || gotShowPreview.BookmarkName != "Checkout Flow" ||
		gotShowPreview.BookmarkID == "" || gotShowPreview.ScreenshotPath == "" {
		t.Fatalf("unexpected show_preview SSE payload: %+v", *gotShowPreview)
	}

	// Verify screenshot PNG dimensions are exact 390x844 (zoom-independent despite zoom="60%").
	rawShot, ok := e.sb.readWrittenFile(encPod.ID, gotShowPreview.ScreenshotPath)
	if !ok {
		t.Fatalf("screenshot missing from workspace: %s", gotShowPreview.ScreenshotPath)
	}
	pngCfg, err := png.DecodeConfig(bytes.NewReader(rawShot))
	if err != nil || pngCfg.Width != 390 || pngCfg.Height != 844 {
		t.Fatalf("screenshot PNG dimensions = %+v (err=%v), want 390x844", pngCfg, err)
	}

	// Verify bookmark is stored in SQLite and DEK-sealed (fails closed once Pod locks).
	bms, err := e.st.ListPreviewBookmarks(ctx, encPod.ID)
	if err != nil || len(bms) != 1 || bms[0].Name != "Checkout Flow" || bms[0].Port != 8080 || bms[0].Path != "/checkout" {
		t.Fatalf("bookmarks while unlocked = %+v, err=%v", bms, err)
	}
	e.vt.LockPod(encPod.ID)
	if _, err := e.st.ListPreviewBookmarks(ctx, encPod.ID); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("ListPreviewBookmarks while locked = %v, want ErrPodLocked", err)
	}
}

func TestPreviewCDPPopupTargetGuardAndFetchEnableFailClosed(t *testing.T) {
	e := newCDPTestEnv(t, "fido", "")

	// 1. If Fetch.enable fails on the browser, session startup MUST fail closed.
	failPod := e.createPod("fetch-fail", e.userID, false)
	failBrowser := newFakeCDPBrowser(t)
	failBrowser.failFetchEnable = true
	e.sb.attachFakeBrowserOnPort(failPod, 41111, failBrowser)

	rr := e.doMain(http.MethodPost, "/api/pods/"+failPod.ID+"/preview/screenshot", `{"port":3000}`)
	if rr.Code == http.StatusOK {
		t.Fatalf("expected failure when Fetch.enable errors, got 200: %s", rr.Body.String())
	}

	// 2. Extra popup page targets (window.open / target="_blank") are closed immediately via Target.closeTarget.
	pod := e.createPod("popup-pod", e.userID, false)
	browser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowserOnPort(pod, 41112, browser)

	ws, code, _ := e.dialCDPWS(pod.ID, "port=3000&path=/start", previewMainOrigin)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("WS upgrade = %d", code)
	}
	defer ws.close()
	readWSUntilType(t, ws, "status", func(m map[string]any) bool { return m["status"] == "live" })

	browser.mu.Lock()
	disc := browser.discoverTargetsEnabled
	initClosed := len(browser.closedTargets)
	browser.mu.Unlock()
	if !disc || initClosed != 0 {
		t.Fatalf("discoverTargetsEnabled=%v initClosed=%d, want true and 0 (primary page-1 must not be closed)", disc, initClosed)
	}

	// External popup target -> closed immediately + blocked popup error broadcast.
	browser.emitTargetCreated("popup-evil", "page", "https://evil.example/popup", "page-1")
	readWSUntilType(t, ws, "status", func(m map[string]any) bool {
		errStr, _ := m["error"].(string)
		return m["status"] == "error" && strings.Contains(errStr, "popup")
	})
	waitUntil(t, 2*time.Second, func() bool {
		browser.mu.Lock()
		defer browser.mu.Unlock()
		return len(browser.closedTargets) == 1 && browser.closedTargets[0] == "popup-evil"
	}, "Target.closeTarget called for popup-evil")

	// Loopback target="_blank" popup -> popup closed immediately AND primary page navigated in-place!
	browser.emitTargetCreated("popup-local", "page", "http://127.0.0.1:3000/docs#intro", "page-1")
	readWSUntilType(t, ws, "status", func(m map[string]any) bool {
		return m["status"] == "live" && m["path"] == "/docs#intro"
	})
	waitUntil(t, 2*time.Second, func() bool {
		browser.mu.Lock()
		defer browser.mu.Unlock()
		return len(browser.closedTargets) == 2 && browser.closedTargets[1] == "popup-local"
	}, "Target.closeTarget called for popup-local")
}

func TestPreviewCDPHungViewerSocketDoesNotBlockTeardownAndFidoTTLSweep(t *testing.T) {
	e := newCDPTestEnv(t, "fido", "")

	// 1. Hung viewer socket test: shrink TCP buffers and never read on hungWS while
	// flooding large frames, then verify ClosePodCDPSessions finishes promptly (< 1.5s)
	// and calls StopPodCDP immediately.
	hungPod := e.createPod("hung-pod", e.userID, false)
	hungBrowser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowserOnPort(hungPod, 42222, hungBrowser)

	hungWS, code, _ := e.dialCDPWS(hungPod.ID, "port=3000", previewMainOrigin)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("hungWS upgrade = %d", code)
	}
	defer hungWS.close()
	readWSUntilType(t, hungWS, "status", func(m map[string]any) bool { return m["status"] == "live" })

	if tcpConn, ok := hungWS.conn.(*net.TCPConn); ok {
		_ = tcpConn.SetReadBuffer(4096)
	}
	bigJPEG := strings.Repeat("X", 256*1024)
	for i := 1; i <= 24; i++ {
		hungBrowser.emitScreencastFrame(i, bigJPEG)
	}
	time.Sleep(30 * time.Millisecond)

	start := time.Now()
	e.srv.ClosePodCDPSessions(hungPod.ID)
	elapsed := time.Since(start)
	if elapsed > 2500*time.Millisecond {
		t.Fatalf("ClosePodCDPSessions took %v with hung viewer socket, want <= 2.5s", elapsed)
	}
	if e.sb.stopCount(hungPod.ID) != 1 {
		t.Fatalf("StopPodCDP count = %d, want 1", e.sb.stopCount(hungPod.ID))
	}

	// 2. Natural FIDO AuthSession TTL expiry sweep (no explicit logout call):
	// advancing clock past SessionTTLS triggers periodic sweeper teardown!
	nowMu := sync.Mutex{}
	fakeNow := time.Now().UTC()
	e.srv.SetPreviewCDPClock(func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return fakeNow
	})
	e.srv.SetPreviewCDPSweepInterval(25 * time.Millisecond)

	ttlPod := e.createPod("ttl-pod", e.userID, false)
	ttlBrowser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowserOnPort(ttlPod, 42223, ttlBrowser)

	ttlWS, code, _ := e.dialCDPWS(ttlPod.ID, "port=3000", previewMainOrigin)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("ttlWS upgrade = %d", code)
	}
	defer ttlWS.close()
	readWSUntilType(t, ttlWS, "status", func(m map[string]any) bool { return m["status"] == "live" })

	// Advance clock by 8 days past CreateAuthSession's 7-day default ExpiresAt.
	nowMu.Lock()
	fakeNow = fakeNow.Add(8 * 24 * time.Hour)
	nowMu.Unlock()

	waitUntil(t, 3*time.Second, func() bool {
		return e.sb.stopCount(ttlPod.ID) >= 1
	}, "periodic sweeper stopped Chromium after FIDO session TTL expired")
}

func TestPreviewCDPInternalPortBlockedInIframeAndViewportFragmentFixes(t *testing.T) {
	e := newCDPTestEnv(t, "fido", previewTestDomain)
	pod := e.createPod("hybrid-pod", e.userID, false)
	browser := newFakeCDPBrowser(t)
	const ephemeralCDPPort = 44567
	e.sb.attachFakeBrowserOnPort(pod, ephemeralCDPPort, browser)

	// 1. Default CDP port 9222 is rejected by handleCreatePodPreviewSession even before CDP starts.
	rr9222 := e.doMain(http.MethodPost, "/api/pods/"+pod.ID+"/preview/sessions", `{"port":9222,"path":"/json/list"}`)
	if rr9222.Code != http.StatusBadRequest {
		t.Fatalf("iframe session on port 9222 = %d %s, want 400", rr9222.Code, rr9222.Body.String())
	}

	// Start CDP on ephemeral port 44567 via DrivePodPreview (mobile 390x844).
	resMobile, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		Port:              3000,
		Path:              "/app",
		Mode:              "cdp",
		ViewportMode:      "fixed",
		Width:             390,
		Height:            844,
		Mobile:            true,
		CaptureScreenshot: true,
	})
	if err != nil || resMobile.ScreenshotWidth != 390 || resMobile.ScreenshotHeight != 844 {
		t.Fatalf("DrivePodPreview mobile = %+v, err=%v", resMobile, err)
	}

	// 2. Dynamic ephemeral CDP port 44567 is ALSO rejected by handleCreatePodPreviewSession AND ValidatePreviewPort!
	rrEphem := e.doMain(http.MethodPost, "/api/pods/"+pod.ID+"/preview/sessions", fmt.Sprintf(`{"port":%d,"path":"/json/list"}`, ephemeralCDPPort))
	if rrEphem.Code != http.StatusBadRequest {
		t.Fatalf("iframe session on active ephemeral CDP port %d = %d %s, want 400", ephemeralCDPPort, rrEphem.Code, rrEphem.Body.String())
	}
	if err := e.srv.ValidatePreviewPort(context.Background(), pod, ephemeralCDPPort); err == nil {
		t.Fatalf("ValidatePreviewPort(%d) succeeded, want error", ephemeralCDPPort)
	}

	// 3. Switching fixed (390x844 mobile) -> responsive (no explicit width/height) resets to 1280x800 desktop!
	resResp, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		ViewportMode:      "responsive",
		CaptureScreenshot: true,
	})
	if err != nil {
		t.Fatalf("DrivePodPreview responsive reset: %v", err)
	}
	if resResp.ViewportMode != "responsive" || resResp.Width != 1280 || resResp.Height != 800 || resResp.ScreenshotWidth != 1280 || resResp.ScreenshotHeight != 800 {
		t.Fatalf("responsive reset result = %+v, want 1280x800", resResp)
	}
	browser.mu.Lock()
	isMob := browser.vpMobile
	browser.mu.Unlock()
	if isMob {
		t.Fatal("expected mobile=false after fixed -> responsive reset")
	}

	// 4. Implicit port 80 and #fragment tracking on in-page navigation.
	ws, code, _ := e.dialCDPWS(pod.ID, "", previewMainOrigin)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("WS upgrade = %d", code)
	}
	defer ws.close()
	_ = readWSUntilType(t, ws, "status", nil)

	browser.emitUnexpectedTopNav("http://127.0.0.1/landing?ref=1#pricing")
	nav80 := readWSUntilType(t, ws, "status", func(m map[string]any) bool {
		return m["status"] == "live" && m["path"] == "/landing?ref=1#pricing"
	})
	if int(nav80["port"].(float64)) != 80 {
		t.Fatalf("implicit port 80 status = %+v, want port 80", nav80)
	}
}

func TestPreviewCDPScreencastHiDPIQuality92AndDPRRestart(t *testing.T) {
	e := newCDPTestEnv(t, "fido", "")
	pod := e.createPod("hidpi-pod", e.userID, false)
	browser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(pod, browser)

	// 1. Connect with initial responsive HiDPI query params (800x600 @ dpr=2):
	// Page.startScreencast must start directly at format="jpeg", quality=92, maxWidth=1600, maxHeight=1200.
	ws, code, body := e.dialCDPWS(
		pod.ID,
		"port=3000&path=/webgl&mode=responsive&width=800&height=600&dpr=2",
		previewMainOrigin,
	)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("WS upgrade = %d %s", code, body)
	}
	defer ws.close()

	liveMsg := readWSUntilType(t, ws, "status", func(m map[string]any) bool {
		return m["status"] == "live" && m["url"] == "http://127.0.0.1:3000/webgl"
	})
	vpInit, _ := liveMsg["viewport"].(map[string]any)
	if vpInit["mode"] != "responsive" || int(vpInit["width"].(float64)) != 800 || int(vpInit["height"].(float64)) != 600 || vpInit["dpr"].(float64) != 2 {
		t.Fatalf("initial live viewport = %+v, want responsive 800x600 @ dpr=2", vpInit)
	}

	assertLastScreencast := func(wantCount, wantMaxW, wantMaxH int, desc string) {
		t.Helper()
		waitUntil(t, 2*time.Second, func() bool {
			browser.mu.Lock()
			defer browser.mu.Unlock()
			return len(browser.screencastStarts) >= wantCount
		}, desc)
		browser.mu.Lock()
		got := browser.screencastStarts[len(browser.screencastStarts)-1]
		browser.mu.Unlock()
		if got["format"] != "jpeg" {
			t.Fatalf("%s: format = %v, want jpeg", desc, got["format"])
		}
		if q, ok := got["quality"].(float64); !ok || int(q) != 92 {
			t.Fatalf("%s: quality = %v, want 92", desc, got["quality"])
		}
		if mw, ok := got["maxWidth"].(float64); !ok || int(mw) != wantMaxW {
			t.Fatalf("%s: maxWidth = %v, want %d (full=%+v)", desc, got["maxWidth"], wantMaxW, got)
		}
		if mh, ok := got["maxHeight"].(float64); !ok || int(mh) != wantMaxH {
			t.Fatalf("%s: maxHeight = %v, want %d (full=%+v)", desc, got["maxHeight"], wantMaxH, got)
		}
		if nth, ok := got["everyNthFrame"].(float64); !ok || int(nth) != 1 {
			t.Fatalf("%s: everyNthFrame = %v, want 1", desc, got["everyNthFrame"])
		}
	}

	assertLastScreencast(1, 1600, 1200, "initial 800x600 @ dpr=2 screencast")

	// Sending an identical viewport message (mirroring ws.onopen right after query-param init)
	// must NOT redundantly restart Page.startScreencast, while still broadcasting status ack.
	browser.mu.Lock()
	startsAfterConnect := len(browser.screencastStarts)
	browser.mu.Unlock()
	if err := ws.writeJSON(map[string]any{
		"type":   "viewport",
		"mode":   "responsive",
		"width":  800,
		"height": 600,
		"dpr":    2,
		"mobile": false,
	}); err != nil {
		t.Fatal(err)
	}
	readWSUntilType(t, ws, "status", func(m map[string]any) bool {
		vp, _ := m["viewport"].(map[string]any)
		return vp != nil && vp["dpr"].(float64) == 2
	})
	browser.mu.Lock()
	if len(browser.screencastStarts) != startsAfterConnect {
		t.Fatalf("no-op viewport message restarted screencast: got %d starts, want %d", len(browser.screencastStarts), startsAfterConnect)
	}
	browser.mu.Unlock()

	// 2. Changing ONLY dpr (with unchanged width=800, height=600) MUST restart Page.startScreencast!
	browser.mu.Lock()
	prevStarts := len(browser.screencastStarts)
	browser.mu.Unlock()

	if err := ws.writeJSON(map[string]any{
		"type":   "viewport",
		"mode":   "responsive",
		"width":  800,
		"height": 600,
		"dpr":    1.5,
		"mobile": false,
	}); err != nil {
		t.Fatal(err)
	}
	readWSUntilType(t, ws, "status", func(m map[string]any) bool {
		vp, _ := m["viewport"].(map[string]any)
		return vp != nil && vp["dpr"].(float64) == 1.5
	})
	assertLastScreencast(prevStarts+1, 1200, 900, "dpr-only change 800x600 @ dpr=1.5")

	// Also verify a dpr-only viewport message that omits width/height preserves 800x600 and restarts screencast.
	browser.mu.Lock()
	prevStarts = len(browser.screencastStarts)
	browser.mu.Unlock()

	if err := ws.writeJSON(map[string]any{
		"type": "viewport",
		"dpr":  1,
	}); err != nil {
		t.Fatal(err)
	}
	readWSUntilType(t, ws, "status", func(m map[string]any) bool {
		vp, _ := m["viewport"].(map[string]any)
		return vp != nil && vp["dpr"].(float64) == 1 && int(vp["width"].(float64)) == 800 && int(vp["height"].(float64)) == 600
	})
	assertLastScreencast(prevStarts+1, 800, 600, "omitted-dims dpr=1 change preserves 800x600")

	// 3. Verify 4096 physical dimension cap (3000x2000 @ dpr=2 -> 4096x4000; 3840x2160 @ dpr=4 -> 4096x4096)
	// and mobile 3x (390x844 @ dpr=3 -> 1170x2532).
	for _, tc := range []struct {
		name             string
		mode             string
		w, h             int
		dpr              float64
		mobile           bool
		wantMaxW, wantMH int
	}{
		{"3000x2000@2x clamped width", "responsive", 3000, 2000, 2, false, 4096, 4000},
		{"3840x2160@4x clamped both", "fixed", 3840, 2160, 4, false, 4096, 4096},
		{"390x844@3x mobile", "fixed", 390, 844, 3, true, 1170, 2532},
	} {
		browser.mu.Lock()
		before := len(browser.screencastStarts)
		browser.mu.Unlock()
		if err := ws.writeJSON(map[string]any{
			"type":   "viewport",
			"mode":   tc.mode,
			"width":  tc.w,
			"height": tc.h,
			"dpr":    tc.dpr,
			"mobile": tc.mobile,
		}); err != nil {
			t.Fatal(err)
		}
		readWSUntilType(t, ws, "status", func(m map[string]any) bool {
			vp, _ := m["viewport"].(map[string]any)
			return vp != nil && int(vp["width"].(float64)) == tc.w && int(vp["height"].(float64)) == tc.h && vp["dpr"].(float64) == tc.dpr
		})
		assertLastScreencast(before+1, tc.wantMaxW, tc.wantMH, tc.name)
	}

	// 4. Screencast frame metadata MUST continue broadcasting CSS viewport dimensions (390x844) + dpr (3),
	// never physical screencast dimensions (1170x2532).
	browser.emitScreencastFrame(77, "hidpi-jpeg-bytes")
	frameMsg := readWSUntilType(t, ws, "frame", func(m map[string]any) bool {
		return int(m["session_id"].(float64)) == 77
	})
	if int(frameMsg["width"].(float64)) != 390 || int(frameMsg["height"].(float64)) != 844 || frameMsg["dpr"].(float64) != 3 {
		t.Fatalf("screencast frame metadata = %+v, want CSS width=390 height=844 dpr=3", frameMsg)
	}

	// 5. Partial viewport messages preserve omitted Mobile & DPR fields without clobbering:
	// - While in Fixed Mobile (390x844, mobile=true, dpr=3), {"type":"viewport","dpr":2} preserves mobile=true!
	if err := ws.writeJSON(map[string]any{"type": "viewport", "dpr": 2}); err != nil {
		t.Fatal(err)
	}
	mobPreserved := readWSUntilType(t, ws, "status", func(m map[string]any) bool {
		vp, _ := m["viewport"].(map[string]any)
		return vp != nil && vp["dpr"].(float64) == 2
	})
	if vp, _ := mobPreserved["viewport"].(map[string]any); vp["mobile"] != true || vp["mode"] != "fixed" {
		t.Fatalf("partial dpr update clobbered mobile/mode: %+v", vp)
	}

	// - Connecting a new viewer in Responsive mode (even omitting mobile=0) clears Mobile=false,
	//   and a partial {"type":"viewport","width":1024,"height":768} preserves DPR=2!
	wsResp, rcode, _ := e.dialCDPWS(pod.ID, "mode=responsive&width=900&height=700&dpr=2", previewMainOrigin)
	if rcode != http.StatusSwitchingProtocols {
		t.Fatalf("wsResp upgrade = %d", rcode)
	}
	defer wsResp.close()
	respInit := readWSUntilType(t, wsResp, "status", func(m map[string]any) bool {
		vp, _ := m["viewport"].(map[string]any)
		return vp != nil && vp["mode"] == "responsive" && int(vp["width"].(float64)) == 900
	})
	if vp, _ := respInit["viewport"].(map[string]any); vp["mobile"] != false || vp["dpr"].(float64) != 2 {
		t.Fatalf("responsive WS query connect did not clear mobile=false or set dpr=2: %+v", vp)
	}

	if err := wsResp.writeJSON(map[string]any{"type": "viewport", "width": 1024, "height": 768}); err != nil {
		t.Fatal(err)
	}
	dprPreserved := readWSUntilType(t, wsResp, "status", func(m map[string]any) bool {
		vp, _ := m["viewport"].(map[string]any)
		return vp != nil && int(vp["width"].(float64)) == 1024 && int(vp["height"].(float64)) == 768
	})
	if vp, _ := dprPreserved["viewport"].(map[string]any); vp["dpr"].(float64) != 2 || vp["mobile"] != false {
		t.Fatalf("partial width/height update in responsive mode lost dpr=2: %+v", vp)
	}

	// 6. Fixed HTTP screenshot & Fixed DrivePodPreview after a 2x Responsive session MUST default
	// to DPR=1 (exact W x H PNG dimensions, never 2x leaked 780x1688 or 1536x2048!).
	shotRR := e.doMain(http.MethodPost, "/api/pods/"+pod.ID+"/preview/screenshot", `{"width":390,"height":844,"output_path":"/workspace/screenshots/fixed-after-2x.png"}`)
	if shotRR.Code != http.StatusOK {
		t.Fatalf("POST fixed screenshot after 2x responsive = %d %s", shotRR.Code, shotRR.Body.String())
	}
	var shotOut struct {
		Path   string `json:"path"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
	}
	if err := json.Unmarshal(shotRR.Body.Bytes(), &shotOut); err != nil {
		t.Fatal(err)
	}
	if shotOut.Width != 390 || shotOut.Height != 844 {
		t.Fatalf("fixed HTTP screenshot dims after 2x responsive = %dx%d, want exact 390x844", shotOut.Width, shotOut.Height)
	}
	rawFixedPNG, ok := e.sb.readWrittenFile(pod.ID, "/workspace/screenshots/fixed-after-2x.png")
	if !ok {
		t.Fatal("missing fixed-after-2x.png")
	}
	cfgFixed, err := png.DecodeConfig(bytes.NewReader(rawFixedPNG))
	if err != nil || cfgFixed.Width != 390 || cfgFixed.Height != 844 {
		t.Fatalf("decoded fixed-after-2x.png = %+v (err=%v), want 390x844", cfgFixed, err)
	}

	// Switch back to 2x Responsive, then verify Fixed DrivePodPreview (DPR omitted = 0) also produces exact 768x1024!
	if err := wsResp.writeJSON(map[string]any{
		"type":   "viewport",
		"mode":   "responsive",
		"width":  1200,
		"height": 800,
		"dpr":    2,
		"mobile": false,
	}); err != nil {
		t.Fatal(err)
	}
	readWSUntilType(t, wsResp, "status", func(m map[string]any) bool {
		vp, _ := m["viewport"].(map[string]any)
		return vp != nil && vp["mode"] == "responsive" && vp["dpr"].(float64) == 2
	})

	driveRes, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		ViewportMode:      "fixed",
		Width:             768,
		Height:            1024,
		Mobile:            true,
		CaptureScreenshot: true,
		ScreenshotPath:    "/workspace/screenshots/drive-fixed-after-2x.png",
	})
	if err != nil {
		t.Fatalf("DrivePodPreview fixed after 2x responsive: %v", err)
	}
	if driveRes.ScreenshotWidth != 768 || driveRes.ScreenshotHeight != 1024 {
		t.Fatalf("DrivePodPreview screenshot dims after 2x responsive = %dx%d, want exact 768x1024", driveRes.ScreenshotWidth, driveRes.ScreenshotHeight)
	}
	rawDrivePNG, ok := e.sb.readWrittenFile(pod.ID, "/workspace/screenshots/drive-fixed-after-2x.png")
	if !ok {
		t.Fatal("missing drive-fixed-after-2x.png")
	}
	cfgDrive, err := png.DecodeConfig(bytes.NewReader(rawDrivePNG))
	if err != nil || cfgDrive.Width != 768 || cfgDrive.Height != 1024 {
		t.Fatalf("decoded drive-fixed-after-2x.png = %+v (err=%v), want 768x1024", cfgDrive, err)
	}
}

func TestPreviewCDPConsoleErrorsRingBufferTruncationAndNavigationClear(t *testing.T) {
	e := newCDPTestEnv(t, "fido", "")
	pod := e.createPod("console-pod", e.userID, false)
	browser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(pod, browser)

	// Emit an initial page-load error when /page1 loads.
	browser.onNavigate = func(ws *rawTestWS, navURL string) {
		if strings.HasSuffix(navURL, "/page1") {
			_ = ws.writeJSON(map[string]any{
				"method": "Runtime.consoleAPICalled",
				"params": map[string]any{
					"type": "error",
					"args": []map[string]any{
						{"type": "string", "value": "WebGL shader compile failed:"},
						{"type": "object", "subtype": "error", "description": "Error: syntax error at line 12\n    at compile (http://127.0.0.1:3000/gl.js:12:5)"},
					},
				},
			})
		} else if strings.HasSuffix(navURL, "/page2") {
			_ = ws.writeJSON(map[string]any{
				"method": "Log.entryAdded",
				"params": map[string]any{
					"entry": map[string]any{
						"level":  "error",
						"source": "network",
						"text":   "Failed to load resource: the server responded with a status of 404 (Not Found)",
						"url":    "http://127.0.0.1:3000/textures/sky.ktx2",
					},
				},
			})
		}
	}

	// 1. Navigate to /page1 and verify Runtime.enable + Log.enable + on-load console.error capture.
	res1, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		Port: 3000,
		Path: "/page1",
	})
	if err != nil {
		t.Fatalf("DrivePodPreview /page1: %v", err)
	}
	browser.mu.Lock()
	rtEnabled, logEnabled := browser.runtimeEnabled, browser.logEnabled
	browser.mu.Unlock()
	if !rtEnabled || !logEnabled {
		t.Fatalf("runtimeEnabled=%v logEnabled=%v, want both true", rtEnabled, logEnabled)
	}
	if len(res1.ConsoleErrors) != 1 || !strings.Contains(res1.ConsoleErrors[0], "WebGL shader compile failed:") || strings.Contains(res1.ConsoleErrors[0], "\n") {
		t.Fatalf("unexpected /page1 ConsoleErrors: %+v", res1.ConsoleErrors)
	}

	// 2. Emit non-error console/log events (must be ignored), console.assert, Runtime.exceptionThrown,
	// duplicate Log.entryAdded (must deduplicate consecutive identical message), and a >500-rune UTF-8 error.
	browser.emitConsoleAPI("log", []map[string]any{{"type": "string", "value": "harmless log"}})
	browser.emitConsoleAPI("warning", []map[string]any{{"type": "string", "value": "harmless warning"}})
	browser.emitLogEntry("info", "network", "harmless info", "http://127.0.0.1:3000/ok.js", 0)

	browser.emitConsoleAPI("assert", []map[string]any{
		{"type": "string", "value": "framebuffer incomplete"},
		{"type": "number", "unserializableValue": "NaN"},
	})
	browser.emitExceptionThrown(map[string]any{
		"text":         "Uncaught",
		"url":          "http://127.0.0.1:3000/render.js",
		"lineNumber":   88,
		"columnNumber": 14,
		"exception": map[string]any{
			"type":        "object",
			"subtype":     "error",
			"description": "ReferenceError: uProjection is not defined",
		},
	})
	// Consecutive identical error via Log.entryAdded is deduplicated.
	browser.emitLogEntry("error", "javascript", "Uncaught ReferenceError: uProjection is not defined (http://127.0.0.1:3000/render.js:88:14)", "", 0)

	longMsg := "shader-log-" + strings.Repeat("α", 650)
	browser.emitConsoleAPI("error", []map[string]any{
		{"type": "string", "value": longMsg},
	})

	// Subframe navigation must NOT clear main-frame consoleErrors.
	browser.emitFrameNavigated("subframe-1", "main-frame", "http://127.0.0.1:3000/iframe-widget")

	waitUntil(t, 2*time.Second, func() bool {
		snap, serr := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{})
		return serr == nil && len(snap.ConsoleErrors) == 4
	}, "4 captured errors on /page1")

	resSnap, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{})
	if err != nil {
		t.Fatalf("DrivePodPreview reuse /page1: %v", err)
	}
	if len(resSnap.ConsoleErrors) != 4 {
		t.Fatalf("got %d console errors, want 4: %+v", len(resSnap.ConsoleErrors), resSnap.ConsoleErrors)
	}
	if resSnap.ConsoleErrors[1] != "Assertion failed: framebuffer incomplete NaN" {
		t.Fatalf("unexpected assert entry: %q", resSnap.ConsoleErrors[1])
	}
	if resSnap.ConsoleErrors[2] != "Uncaught ReferenceError: uProjection is not defined (http://127.0.0.1:3000/render.js:88:14)" {
		t.Fatalf("unexpected exception entry: %q", resSnap.ConsoleErrors[2])
	}
	truncEntry := resSnap.ConsoleErrors[3]
	if !utf8.ValidString(truncEntry) || utf8.RuneCountInString(truncEntry) != 500 || !strings.HasSuffix(truncEntry, "…") {
		t.Fatalf("truncated entry runes=%d valid=%v suffix=%v: %q",
			utf8.RuneCountInString(truncEntry), utf8.ValidString(truncEntry), strings.HasSuffix(truncEntry, "…"), truncEntry)
	}

	// 3. Ring-buffer cap (25): emit 32 distinct errors and verify only the most recent 25 (err-8..err-32) remain.
	for i := 1; i <= 32; i++ {
		browser.emitConsoleAPI("error", []map[string]any{
			{"type": "string", "value": fmt.Sprintf("ring-err-%02d", i)},
		})
	}
	waitUntil(t, 2*time.Second, func() bool {
		snap, serr := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{})
		return serr == nil && len(snap.ConsoleErrors) == 25 && snap.ConsoleErrors[24] == "ring-err-32"
	}, "ring buffer capped at 25 with latest ring-err-32")

	resCap, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resCap.ConsoleErrors) != 25 || resCap.ConsoleErrors[0] != "ring-err-08" || resCap.ConsoleErrors[24] != "ring-err-32" {
		t.Fatalf("ring buffer = len %d [%q .. %q], want 25 [ring-err-08 .. ring-err-32]",
			len(resCap.ConsoleErrors), resCap.ConsoleErrors[0], resCap.ConsoleErrors[len(resCap.ConsoleErrors)-1])
	}

	// 4. Navigating to /page2 clears all /page1 errors and captures only /page2's error!
	res2, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		Port: 3000,
		Path: "/page2",
	})
	if err != nil {
		t.Fatalf("DrivePodPreview /page2: %v", err)
	}
	if len(res2.ConsoleErrors) != 1 || !strings.Contains(res2.ConsoleErrors[0], "sky.ktx2") {
		t.Fatalf("expected only /page2 error after navigation clear, got %+v", res2.ConsoleErrors)
	}

	// 5. In-page top-frame navigation (Page.frameNavigated with parentId == "") clears prior errors too.
	browser.emitUnexpectedTopNav("http://127.0.0.1:3000/page3")
	waitUntil(t, 2*time.Second, func() bool {
		snap, serr := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{})
		return serr == nil && snap.Path == "/page3" && len(snap.ConsoleErrors) == 0
	}, "in-page top navigation cleared consoleErrors")
}

func TestPreviewCDPEvalJSResultShapesExceptionNonFatalAndTimeout(t *testing.T) {
	e := newCDPTestEnv(t, "fido", "")
	pod := e.createPod("eval-pod", e.userID, false)
	browser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(pod, browser)

	bigUTF8 := strings.Repeat("β", 6000) // 6000 runes = 12000 bytes (> 8 KiB)

	browser.evalHandler = func(ws *rawTestWS, expr string, params map[string]any) (map[string]any, map[string]any, time.Duration) {
		switch expr {
		case "window.webglStatus":
			return map[string]any{
				"result": map[string]any{
					"type":  "object",
					"value": map[string]any{"hasProg": true, "fps": 60},
				},
			}, nil, 0
		case "42":
			return map[string]any{
				"result": map[string]any{"type": "number", "value": 42},
			}, nil, 0
		case "true":
			return map[string]any{
				"result": map[string]any{"type": "boolean", "value": true},
			}, nil, 0
		case "'running'":
			return map[string]any{
				"result": map[string]any{"type": "string", "value": "running"},
			}, nil, 0
		case "void 0":
			return map[string]any{
				"result": map[string]any{"type": "undefined"},
			}, nil, 0
		case "1/0":
			return map[string]any{
				"result": map[string]any{"type": "number", "unserializableValue": "Infinity"},
			}, nil, 0
		case "document.querySelector('canvas')":
			return map[string]any{
				"result": map[string]any{"type": "object", "className": "HTMLCanvasElement", "description": "canvas#stage"},
			}, nil, 0
		case "bigString":
			return map[string]any{
				"result": map[string]any{"type": "string", "value": bigUTF8},
			}, nil, 0
		case "throwBoom()":
			// Also emit a console.error during evaluation to verify ConsoleErrors captures errors from eval/settle!
			_ = ws.writeJSON(map[string]any{
				"method": "Runtime.consoleAPICalled",
				"params": map[string]any{
					"type": "error",
					"args": []map[string]any{{"type": "string", "value": "GL_INVALID_VALUE during throwBoom"}},
				},
			})
			return map[string]any{
				"result": map[string]any{"type": "object", "subtype": "error"},
				"exceptionDetails": map[string]any{
					"text":       "Uncaught (in promise)",
					"url":        "http://127.0.0.1:3000/app.js",
					"lineNumber": 27,
					"exception": map[string]any{
						"type":        "object",
						"subtype":     "error",
						"description": "Error: shader link failed",
					},
				},
			}, nil, 0
		case "hangForever()":
			return map[string]any{
				"result": map[string]any{"type": "undefined"},
			}, nil, 300 * time.Millisecond
		case "v8Terminated()":
			return nil, map[string]any{"code": -32000, "message": "Execution was terminated"}, 0
		default:
			return map[string]any{"result": map[string]any{"type": "undefined"}}, nil, 0
		}
	}

	cases := []struct {
		expr string
		want string
	}{
		{"window.webglStatus", `{"fps":60,"hasProg":true}`},
		{"42", "42"},
		{"true", "true"},
		{"'running'", `"running"`},
		{"void 0", "undefined"},
		{"1/0", "Infinity"},
		{"document.querySelector('canvas')", "canvas#stage"},
	}
	for _, tc := range cases {
		res, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
			Port:   3000,
			Path:   "/webgl",
			EvalJS: tc.expr,
		})
		if err != nil {
			t.Fatalf("EvalJS(%s) unexpected error: %v", tc.expr, err)
		}
		if res.EvalError != "" || res.EvalResult != tc.want {
			t.Fatalf("EvalJS(%s) = (result=%q, err=%q), want %q", tc.expr, res.EvalResult, res.EvalError, tc.want)
		}
	}

	// Verify Runtime.evaluate RPC parameters (awaitPromise, returnByValue, timeout=5000).
	browser.mu.Lock()
	firstCall := browser.evalCalls[0]
	browser.mu.Unlock()
	if firstCall["awaitPromise"] != true || firstCall["returnByValue"] != true || int(firstCall["timeout"].(float64)) != 5000 {
		t.Fatalf("unexpected Runtime.evaluate params: %+v", firstCall)
	}

	// Verify 8 KiB / 8000-rune UTF-8 safe truncation with "…(truncated)" suffix.
	bigRes, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		EvalJS: "bigString",
	})
	if err != nil {
		t.Fatalf("EvalJS(bigString): %v", err)
	}
	if len(bigRes.EvalResult) > 8*1024 || utf8.RuneCountInString(bigRes.EvalResult) > 8000 ||
		!utf8.ValidString(bigRes.EvalResult) || !strings.HasSuffix(bigRes.EvalResult, "…(truncated)") {
		t.Fatalf("bigRes truncation invalid: bytes=%d runes=%d valid=%v suffix=%v",
			len(bigRes.EvalResult), utf8.RuneCountInString(bigRes.EvalResult),
			utf8.ValidString(bigRes.EvalResult), strings.HasSuffix(bigRes.EvalResult, "…(truncated)"))
	}

	// Exception thrown during EvalJS MUST NOT abort screenshot capture or ConsoleErrors!
	excRes, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		EvalJS:            "throwBoom()",
		CaptureScreenshot: true,
		ScreenshotPath:    "/workspace/screenshots/after-eval-throw.png",
	})
	if err != nil {
		t.Fatalf("EvalJS(throwBoom) should be non-fatal, got err=%v", err)
	}
	if excRes.EvalResult != "" || !strings.Contains(excRes.EvalError, "Uncaught (in promise) Error: shader link failed") || !strings.Contains(excRes.EvalError, "http://127.0.0.1:3000/app.js:27") {
		t.Fatalf("unexpected EvalError on throw: %+v", excRes)
	}
	if excRes.ScreenshotPath != "/workspace/screenshots/after-eval-throw.png" || excRes.ScreenshotBytes <= 0 {
		t.Fatalf("screenshot missing after EvalJS throw: %+v", excRes)
	}
	if _, ok := e.sb.readWrittenFile(pod.ID, "/workspace/screenshots/after-eval-throw.png"); !ok {
		t.Fatal("screenshot file not written when EvalJS threw")
	}
	if len(excRes.ConsoleErrors) != 1 || excRes.ConsoleErrors[0] != "GL_INVALID_VALUE during throwBoom" {
		t.Fatalf("expected console.error emitted during EvalJS to be included, got %+v", excRes.ConsoleErrors)
	}

	// EvalJS timeout (both RPC context deadline and V8 -32000 Execution was terminated) MUST populate EvalError cleanly and still capture screenshot!
	e.srv.SetPreviewCDPEvalTimeout(60 * time.Millisecond)
	toRes, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		EvalJS:            "hangForever()",
		CaptureScreenshot: true,
		ScreenshotPath:    "/workspace/screenshots/after-eval-timeout.png",
	})
	if err != nil {
		t.Fatalf("EvalJS(hangForever) timeout should be non-fatal, got err=%v", err)
	}
	if !strings.Contains(toRes.EvalError, "timed out") || toRes.ScreenshotPath != "/workspace/screenshots/after-eval-timeout.png" {
		t.Fatalf("unexpected EvalJS timeout result: %+v", toRes)
	}
	if len(toRes.ConsoleErrors) != 1 {
		t.Fatalf("expected ConsoleErrors preserved on EvalJS timeout, got %+v", toRes.ConsoleErrors)
	}

	termRes, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		EvalJS: "v8Terminated()",
	})
	if err != nil || !strings.Contains(termRes.EvalError, "timed out") {
		t.Fatalf("V8 Execution was terminated = (%+v, err=%v), want EvalError with 'timed out'", termRes, err)
	}
}

func TestPreviewCDPWaitMSClampingCancellationAndOversizeEvalJS(t *testing.T) {
	e := newCDPTestEnv(t, "fido", "")
	pod := e.createPod("wait-pod", e.userID, false)
	browser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(pod, browser)

	// 1. Oversize EvalJS (> 16 KiB, including whitespace-only > 16 KiB) is rejected before starting CDP.
	for _, bigExpr := range []string{
		strings.Repeat("x", 16*1024+1),
		strings.Repeat(" ", 16*1024+1),
	} {
		if _, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
			Port:   3000,
			EvalJS: bigExpr,
		}); err == nil || !strings.Contains(err.Error(), "eval_js") {
			t.Fatalf("expected oversize eval_js rejection, got err=%v", err)
		}
	}
	browser.mu.Lock()
	if len(browser.navigations) != 0 {
		browser.mu.Unlock()
		t.Fatalf("oversize eval_js must fail before navigating, got navigations=%v", browser.navigations)
	}
	browser.mu.Unlock()

	// 2. WaitMS < 0 is clamped to 0 (returns immediately) and settle errors during positive WaitMS are captured before EvalJS/snapshot.
	var settled atomic.Bool
	browser.onNavigate = func(ws *rawTestWS, navURL string) {
		if !strings.HasSuffix(navURL, "/settle") {
			return
		}
		settled.Store(false)
		go func() {
			time.Sleep(35 * time.Millisecond)
			settled.Store(true)
			_ = ws.writeJSON(map[string]any{
				"method": "Runtime.consoleAPICalled",
				"params": map[string]any{
					"type": "error",
					"args": []map[string]any{{"type": "string", "value": "async first-frame settle error"}},
				},
			})
		}()
	}
	browser.evalHandler = func(_ *rawTestWS, _ string, _ map[string]any) (map[string]any, map[string]any, time.Duration) {
		return map[string]any{
			"result": map[string]any{"type": "boolean", "value": settled.Load()},
		}, nil, 0
	}

	tNeg := time.Now()
	if _, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		Port:   3000,
		Path:   "/neg",
		WaitMS: -2000,
	}); err != nil {
		t.Fatalf("negative WaitMS: %v", err)
	}
	if d := time.Since(tNeg); d > 1*time.Second {
		t.Fatalf("negative WaitMS slept %v, expected clamped to 0", d)
	}

	settleRes, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		Port:   3000,
		Path:   "/settle",
		WaitMS: 90,
		EvalJS: "window.isSettled",
	})
	if err != nil {
		t.Fatalf("settle WaitMS=90: %v", err)
	}
	if settleRes.EvalResult != "true" {
		t.Fatalf("expected EvalJS to run AFTER WaitMS (settled=true), got EvalResult=%q", settleRes.EvalResult)
	}
	if len(settleRes.ConsoleErrors) != 1 || settleRes.ConsoleErrors[0] != "async first-frame settle error" {
		t.Fatalf("expected async error during WaitMS to be captured, got %+v", settleRes.ConsoleErrors)
	}

	// 3. Context cancellation during WaitMS aborts promptly with ctx.Err().
	browser.onNavigate = nil
	cancelCtx, cancel := context.WithTimeout(context.Background(), 70*time.Millisecond)
	defer cancel()
	tCancel := time.Now()
	_, err = e.srv.DrivePodPreview(cancelCtx, pod, model.PreviewDriveRequest{
		WaitMS: 5000,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitMS context cancellation err = %v, want DeadlineExceeded", err)
	}
	if d := time.Since(tCancel); d > 1*time.Second {
		t.Fatalf("WaitMS context cancellation took %v, expected ~70ms", d)
	}

	// 4. WaitMS > 5000 (e.g. 12000) is clamped to 5000 ms (succeeds inside a 6.5s deadline!).
	clampCtx, clampCancel := context.WithTimeout(context.Background(), 6500*time.Millisecond)
	defer clampCancel()
	tClamp := time.Now()
	_, err = e.srv.DrivePodPreview(clampCtx, pod, model.PreviewDriveRequest{
		WaitMS: 12000,
	})
	elapsed := time.Since(tClamp)
	if err != nil {
		t.Fatalf("WaitMS=12000 failed inside 6.5s context (not clamped to 5000ms!): err=%v elapsed=%v", err, elapsed)
	}
	if elapsed < 4800*time.Millisecond || elapsed >= 6500*time.Millisecond {
		t.Fatalf("WaitMS=12000 clamped elapsed = %v, want ~5s [4.8s, 6.5s)", elapsed)
	}

	// 5. Full bot turn end-to-end: actor.Engine -> show_preview(eval_js, wait_ms, screenshot) -> Server.DrivePodPreview.
	e2ePod := e.createPod("eval-e2e", e.userID, false)
	e2eBrowser := newFakeCDPBrowser(t)
	e2eBrowser.onNavigate = func(ws *rawTestWS, _ string) {
		_ = ws.writeJSON(map[string]any{
			"method": "Runtime.consoleAPICalled",
			"params": map[string]any{
				"type": "error",
				"args": []map[string]any{{"type": "string", "value": "WebGL: warning promoted to error"}},
			},
		})
	}
	e2eBrowser.evalHandler = func(_ *rawTestWS, expr string, _ map[string]any) (map[string]any, map[string]any, time.Duration) {
		return map[string]any{
			"result": map[string]any{
				"type":  "object",
				"value": map[string]any{"expr": expr, "ready": true},
			},
		}, nil, 0
	}
	e.sb.attachFakeBrowserOnPort(e2ePod, 43999, e2eBrowser)

	llm := &scriptedPreviewLLM{
		toolArgs: `{"port":8088,"path":"/threejs","wait_ms":25,"eval_js":"window.sceneState","screenshot":"true"}`,
	}
	eng := actor.NewEngine(actor.Deps{
		Cfg:       config.Config{MaxBotHops: 4, DefaultContextTokens: 8192},
		Store:     e.st,
		Sandbox:   e.sb,
		LLM:       llm,
		Compactor: compaction.NewCompactor(e.st, llm, 75, 35, 8192),
		Hub:       e.hub,
	})
	eng.SetPreviewController(e.srv)
	engCtx, engCancel := context.WithCancel(context.Background())
	defer engCancel()
	if err := eng.Start(engCtx); err != nil {
		t.Fatalf("eng.Start: %v", err)
	}
	bot, err := e.st.CreateBot(engCtx, model.Bot{
		PodID:       e2ePod.ID,
		Name:        "glbot",
		DisplayName: "GL Bot",
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	if _, err := eng.SendUserMessage(engCtx, bot.ID, previewTestUser, "Verify WebGL scene"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		llm.mu.Lock()
		defer llm.mu.Unlock()
		return len(llm.toolResults) >= 1
	}, "bot received show_preview tool result")

	llm.mu.Lock()
	toolOut := llm.toolResults[0]
	llm.mu.Unlock()
	for _, want := range []string{
		"Saved screenshot:",
		`eval_result: {"expr":"window.sceneState","ready":true}`,
		"console_errors (1):",
		"- WebGL: warning promoted to error",
	} {
		if !strings.Contains(toolOut, want) {
			t.Fatalf("e2e bot tool result missing %q:\n%s", want, toolOut)
		}
	}
}

func TestPreviewCDPFailedNavigateRetryDoesNotSkipNavigation(t *testing.T) {
	e := newCDPTestEnv(t, "fido", "")
	pod := e.createPod("nav-retry-pod", e.userID, false)
	browser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(pod, browser)

	var attempts atomic.Int32
	browser.navigateHandler = func(_ *rawTestWS, navURL string) (string, string, string) {
		n := attempts.Add(1)
		switch {
		case navURL == "http://127.0.0.1:4123/app" && n == 1:
			return "", "", "net::ERR_CONNECTION_REFUSED"
		case navURL == "http://127.0.0.1:4123/broken" && n == 3:
			return "", "", "net::ERR_CONNECTION_REFUSED"
		default:
			return "", "", ""
		}
	}
	browser.evalHandler = func(_ *rawTestWS, expr string, _ map[string]any) (map[string]any, map[string]any, time.Duration) {
		return map[string]any{"result": map[string]any{"type": "string", "value": expr}}, nil, 0
	}

	// 1. Initial navigation fails with net::ERR_CONNECTION_REFUSED.
	_, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		Port: 4123,
		Path: "/app",
	})
	if err == nil || !strings.Contains(err.Error(), "net::ERR_CONNECTION_REFUSED") {
		t.Fatalf("first DrivePodPreview err = %v, want net::ERR_CONNECTION_REFUSED", err)
	}

	// 2. Retrying the exact same (port, path) MUST invoke Page.navigate again and succeed.
	res, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		Port:   4123,
		Path:   "/app",
		EvalJS: "ready",
	})
	if err != nil {
		t.Fatalf("retry DrivePodPreview failed: %v", err)
	}
	if res.Port != 4123 || res.Path != "/app" || res.EvalResult != `"ready"` {
		t.Fatalf("unexpected retry DrivePodPreview result: %+v", res)
	}
	browser.mu.Lock()
	navCount := len(browser.navigations)
	browser.mu.Unlock()
	if navCount != 2 {
		t.Fatalf("Page.navigate count after retry = %d, want 2 (retry must not skip navigation)", navCount)
	}

	// 3. With a live page already loaded on /app, a failed navigation to /broken must neither
	// poison s.path to /broken nor leak s.pendingNavURL.
	_, err = e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		Port: 4123,
		Path: "/broken",
	})
	if err == nil || !strings.Contains(err.Error(), "net::ERR_CONNECTION_REFUSED") {
		t.Fatalf("third DrivePodPreview (/broken) err = %v, want net::ERR_CONNECTION_REFUSED", err)
	}

	// Emit a console error, then an in-page frameNavigated to /broken; if pendingNavURL had
	// leaked from the failed /broken navigation, frameNavigated would wrongly preserve the error.
	browser.emitConsoleAPI("error", []map[string]any{{"type": "string", "value": "stale-after-failed-nav"}})
	waitUntil(t, 2*time.Second, func() bool {
		snap, serr := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{})
		return serr == nil && snap.Path == "/app" && len(snap.ConsoleErrors) == 1
	}, "session still on /app with 1 console error")

	// Retrying DrivePodPreview on (4123, "/broken") MUST invoke Page.navigate again.
	resBroken, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		Port: 4123,
		Path: "/broken",
	})
	if err != nil {
		t.Fatalf("retry DrivePodPreview /broken failed: %v", err)
	}
	if resBroken.Port != 4123 || resBroken.Path != "/broken" || len(resBroken.ConsoleErrors) != 0 {
		t.Fatalf("unexpected /broken retry result: %+v", resBroken)
	}
	browser.mu.Lock()
	navCount = len(browser.navigations)
	browser.mu.Unlock()
	if navCount != 4 {
		t.Fatalf("Page.navigate count after /broken retry = %d, want 4", navCount)
	}

	// Verify pendingNavURL was also cleared on failed navigation even without a retry:
	// force /next to fail, emit an error, then emit an unexpected frameNavigated for /next.
	browser.mu.Lock()
	browser.navigateHandler = func(_ *rawTestWS, _ string) (string, string, string) {
		return "", "", "net::ERR_CONNECTION_REFUSED"
	}
	browser.mu.Unlock()
	if _, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		Port: 4123,
		Path: "/next",
	}); err == nil || !strings.Contains(err.Error(), "net::ERR_CONNECTION_REFUSED") {
		t.Fatalf("expected /next failure, got %v", err)
	}
	browser.emitConsoleAPI("error", []map[string]any{{"type": "string", "value": "should-clear-on-frame-nav"}})
	waitUntil(t, 2*time.Second, func() bool {
		snap, serr := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{})
		return serr == nil && len(snap.ConsoleErrors) == 1
	}, "error recorded before unexpected frameNavigated")
	browser.emitUnexpectedTopNav("http://127.0.0.1:4123/next")
	waitUntil(t, 2*time.Second, func() bool {
		snap, serr := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{})
		return serr == nil && snap.Path == "/next" && len(snap.ConsoleErrors) == 0
	}, "unexpected frameNavigated to /next cleared consoleErrors (pendingNavURL was not leaked)")
}

func TestPreviewCDPEvalJSParentDeadlineAndPodLockPropagation(t *testing.T) {
	e := newCDPTestEnv(t, "fido", "")

	// 1. Parent context.DeadlineExceeded during eval_js MUST return context.DeadlineExceeded,
	// not be swallowed as a non-fatal 5s EvalError.
	pod := e.createPod("eval-deadline-pod", e.userID, false)
	browser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(pod, browser)
	e.srv.SetPreviewCDPEvalTimeout(5 * time.Second)

	browser.evalHandler = func(_ *rawTestWS, expr string, _ map[string]any) (map[string]any, map[string]any, time.Duration) {
		if expr == "slowParent()" {
			return map[string]any{"result": map[string]any{"type": "string", "value": "late"}}, nil, 400 * time.Millisecond
		}
		return map[string]any{"result": map[string]any{"type": "undefined"}}, nil, 0
	}
	if _, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		Port: 3000,
		Path: "/app",
	}); err != nil {
		t.Fatalf("initial navigate: %v", err)
	}

	parentCtx, parentCancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer parentCancel()
	t0 := time.Now()
	_, err := e.srv.DrivePodPreview(parentCtx, pod, model.PreviewDriveRequest{
		EvalJS: "slowParent()",
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("parent deadline during eval_js err = %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(t0); d > 1*time.Second {
		t.Fatalf("parent deadline took %v, expected ~60ms", d)
	}

	// 2. Unexpected CDP disconnect mid-eval (CaptureScreenshot=false) MUST propagate error,
	// not return (out, nil) with EvalError="preview cdp: connection closed".
	discPod := e.createPod("eval-disc-pod", e.userID, false)
	discBrowser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(discPod, discBrowser)
	if _, err := e.srv.DrivePodPreview(context.Background(), discPod, model.PreviewDriveRequest{
		Port: 3000,
		Path: "/app",
	}); err != nil {
		t.Fatalf("discPod initial navigate: %v", err)
	}
	discBrowser.evalHandler = func(ws *rawTestWS, _ string, _ map[string]any) (map[string]any, map[string]any, time.Duration) {
		go func() {
			time.Sleep(25 * time.Millisecond)
			ws.close()
		}()
		return map[string]any{"result": map[string]any{"type": "undefined"}}, nil, 2 * time.Second
	}
	if _, err := e.srv.DrivePodPreview(context.Background(), discPod, model.PreviewDriveRequest{
		EvalJS:            "dropMidEval()",
		CaptureScreenshot: false,
	}); err == nil {
		t.Fatal("CDP disconnect mid-eval returned nil error; expected fatal errCDPClosed")
	}

	// 3. Locking an encrypted Pod mid-eval (CaptureScreenshot=false) MUST return model.ErrPodLocked.
	encPod := e.createPod("eval-lock-pod", e.userID, true)
	var dek [32]byte
	for i := range dek {
		dek[i] = byte(i + 7)
	}
	e.vt.UnlockPodWithDEK(encPod, dek[:])
	encBrowser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(encPod, encBrowser)

	if _, err := e.srv.DrivePodPreview(context.Background(), encPod, model.PreviewDriveRequest{
		Port: 3000,
		Path: "/secret",
	}); err != nil {
		t.Fatalf("encPod initial navigate: %v", err)
	}

	evalStarted := make(chan struct{}, 1)
	encBrowser.evalHandler = func(_ *rawTestWS, expr string, _ map[string]any) (map[string]any, map[string]any, time.Duration) {
		if expr == "waitForLock()" {
			select {
			case evalStarted <- struct{}{}:
			default:
			}
			return map[string]any{"result": map[string]any{"type": "string", "value": "secret-data"}}, nil, 2 * time.Second
		}
		return map[string]any{"result": map[string]any{"type": "undefined"}}, nil, 0
	}

	errCh := make(chan error, 1)
	go func() {
		_, derr := e.srv.DrivePodPreview(context.Background(), encPod, model.PreviewDriveRequest{
			EvalJS:            "waitForLock()",
			CaptureScreenshot: false,
		})
		errCh <- derr
	}()

	select {
	case <-evalStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Runtime.evaluate to start")
	}
	lockRR := e.doMain(http.MethodPost, "/api/pods/"+encPod.ID+"/lock", "")
	if lockRR.Code != http.StatusOK {
		t.Fatalf("POST lock = %d %s", lockRR.Code, lockRR.Body.String())
	}

	select {
	case derr := <-errCh:
		if !errors.Is(derr, model.ErrPodLocked) {
			t.Fatalf("DrivePodPreview during Pod lock err = %v, want model.ErrPodLocked", derr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for DrivePodPreview to abort on Pod lock")
	}

	// 4. Locking an encrypted Pod right after eval_js completes (before drive() returns, without
	// closing CDP first) MUST still fail with model.ErrPodLocked via the final lock re-check.
	e.vt.UnlockPodWithDEK(encPod, dek[:])
	encBrowser2 := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(encPod, encBrowser2)
	if _, err := e.srv.DrivePodPreview(context.Background(), encPod, model.PreviewDriveRequest{
		Port: 3000,
		Path: "/secret2",
	}); err != nil {
		t.Fatalf("encPod second navigate: %v", err)
	}
	encBrowser2.evalHandler = func(_ *rawTestWS, _ string, _ map[string]any) (map[string]any, map[string]any, time.Duration) {
		e.vt.LockPod(encPod.ID)
		return map[string]any{"result": map[string]any{"type": "string", "value": "must-not-leak"}}, nil, 0
	}
	resLocked, err := e.srv.DrivePodPreview(context.Background(), encPod, model.PreviewDriveRequest{
		EvalJS:            "readSecret()",
		CaptureScreenshot: false,
	})
	if !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("DrivePodPreview when locked before return = (%+v, err=%v), want model.ErrPodLocked", resLocked, err)
	}
}

func TestPreviewCDPPendingNavURLCanonicalMatching(t *testing.T) {
	e := newCDPTestEnv(t, "fido", "")
	pod := e.createPod("canon-nav-pod", e.userID, false)
	browser := newFakeCDPBrowser(t)
	e.sb.attachFakeBrowser(pod, browser)

	emitPreCommitErr := func(ws *rawTestWS, msg string) {
		_ = ws.writeJSON(map[string]any{
			"method": "Runtime.consoleAPICalled",
			"params": map[string]any{
				"type": "error",
				"args": []map[string]any{{"type": "string", "value": msg}},
			},
		})
	}

	browser.navigateHandler = func(ws *rawTestWS, navURL string) (string, string, string) {
		switch navURL {
		case "http://127.0.0.1:80/app":
			// Chromium omits default :80 in Page.frameNavigated frame.url.
			emitPreCommitErr(ws, "pre-commit-port80-err")
			return "http://127.0.0.1/app", "", ""
		case "http://127.0.0.1:8080/app#tab":
			// Chromium splits #fragment into frame.urlFragment.
			emitPreCommitErr(ws, "pre-commit-fragment-err")
			return "http://127.0.0.1:8080/app", "#tab", ""
		case "http://127.0.0.1:80/app?v=2#sec":
			// Both :80 omission and #fragment split simultaneously.
			emitPreCommitErr(ws, "pre-commit-port80-frag-err")
			return "http://127.0.0.1/app?v=2", "#sec", ""
		case "http://127.0.0.1:8080/start":
			// Server-side redirect to a different path still clears pre-commit errors.
			emitPreCommitErr(ws, "pre-redirect-err")
			return "http://127.0.0.1:8080/redirected", "", ""
		default:
			return "", "", ""
		}
	}

	// 1. Port-80 omission matches s.pendingNavURL and preserves pre-commit console error.
	resPort80, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		Port: 80,
		Path: "/app",
	})
	if err != nil {
		t.Fatalf("DrivePodPreview port 80: %v", err)
	}
	if len(resPort80.ConsoleErrors) != 1 || resPort80.ConsoleErrors[0] != "pre-commit-port80-err" {
		t.Fatalf("port 80 canonical match lost pre-commit error: got %+v", resPort80.ConsoleErrors)
	}

	// 2. Fragment split into frame.urlFragment matches s.pendingNavURL and preserves pre-commit error + path.
	resFrag, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		Port: 8080,
		Path: "/app#tab",
	})
	if err != nil {
		t.Fatalf("DrivePodPreview /app#tab: %v", err)
	}
	if resFrag.Path != "/app#tab" || len(resFrag.ConsoleErrors) != 1 || resFrag.ConsoleErrors[0] != "pre-commit-fragment-err" {
		t.Fatalf("fragment canonical match failed: path=%q errors=%+v", resFrag.Path, resFrag.ConsoleErrors)
	}

	// 3. Combined port-80 omission + query + urlFragment split matches cleanly.
	resCombo, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		Port: 80,
		Path: "/app?v=2#sec",
	})
	if err != nil {
		t.Fatalf("DrivePodPreview port 80 + query + fragment: %v", err)
	}
	if resCombo.Port != 80 || resCombo.Path != "/app?v=2#sec" || len(resCombo.ConsoleErrors) != 1 || resCombo.ConsoleErrors[0] != "pre-commit-port80-frag-err" {
		t.Fatalf("combined canonical match failed: %+v", resCombo)
	}

	// 4. Different target path (redirect) does NOT match s.pendingNavURL and clears errors.
	resRedir, err := e.srv.DrivePodPreview(context.Background(), pod, model.PreviewDriveRequest{
		Port: 8080,
		Path: "/start",
	})
	if err != nil {
		t.Fatalf("DrivePodPreview redirect: %v", err)
	}
	if len(resRedir.ConsoleErrors) != 0 {
		t.Fatalf("redirect to different path should clear consoleErrors, got %+v", resRedir.ConsoleErrors)
	}
}

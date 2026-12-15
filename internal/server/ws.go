package server

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	wsGUID       = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxWSMessage = 512 * 1024 // 512 KiB reassembled message cap
)

// wsConn is a minimal server-side RFC 6455 WebSocket connection.
type wsConn struct {
	conn net.Conn
	br   *bufio.Reader
	wmu  sync.Mutex
}

// upgradeWebSocket validates the RFC 6455 handshake and hijacks the HTTP
// connection, returning a ready-to-use *wsConn.
func upgradeWebSocket(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if r.Method != http.MethodGet {
		return nil, errors.New("ws: handshake must be GET")
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return nil, errors.New("ws: missing Upgrade: websocket")
	}
	if !headerContainsToken(r.Header.Get("Connection"), "upgrade") {
		return nil, errors.New("ws: missing Connection: upgrade")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		return nil, errors.New("ws: missing Sec-WebSocket-Key")
	}

	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])

	rc := http.NewResponseController(w)
	conn, brw, err := rc.Hijack()
	if err != nil {
		return nil, err
	}
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := brw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := brw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &wsConn{conn: conn, br: brw.Reader}, nil
}

func headerContainsToken(header, token string) bool {
	for _, part := range strings.Split(header, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

// ReadMessage reads the next data message, reassembling fragmented frames up to
// 512 KiB. Client frames are unmasked. Ping frames are auto-answered with Pong;
// a Close frame is echoed and returned with io.EOF.
func (c *wsConn) ReadMessage() (opcode byte, payload []byte, err error) {
	var msgOpcode byte
	var buf []byte
	for {
		fop, fin, data, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}
		switch fop {
		case 0x8: // close
			_ = c.writeControl(0x8, data)
			return 0x8, data, io.EOF
		case 0x9: // ping
			_ = c.writeControl(0xA, data)
			continue
		case 0xA: // pong
			continue
		case 0x1, 0x2: // text / binary
			if msgOpcode != 0 {
				return 0, nil, errors.New("ws: unexpected data frame during fragmented message")
			}
			msgOpcode = fop
			buf = append(buf[:0], data...)
		case 0x0: // continuation
			if msgOpcode == 0 {
				return 0, nil, errors.New("ws: continuation frame without start")
			}
			if len(buf)+len(data) > maxWSMessage {
				return 0, nil, fmt.Errorf("ws: fragmented message too large (>%d bytes)", maxWSMessage)
			}
			buf = append(buf, data...)
		default:
			return 0, nil, fmt.Errorf("ws: unsupported opcode 0x%x", fop)
		}
		if fin {
			return msgOpcode, buf, nil
		}
	}
}

// readFrame reads a single frame header + payload and unmasks client payload.
func (c *wsConn) readFrame() (opcode byte, fin bool, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(c.br, hdr[:]); err != nil {
		return 0, false, nil, err
	}
	fin = hdr[0]&0x80 != 0
	opcode = hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7f)

	switch length {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return 0, false, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return 0, false, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > maxWSMessage {
		return 0, false, nil, fmt.Errorf("ws: message too large (%d bytes)", length)
	}

	var maskKey [4]byte
	if masked {
		if _, err = io.ReadFull(c.br, maskKey[:]); err != nil {
			return 0, false, nil, err
		}
	} else {
		// RFC 6455 requires client-to-server frames to be masked.
		return 0, false, nil, errors.New("ws: client frame not masked")
	}

	payload = make([]byte, length)
	if length > 0 {
		if _, err = io.ReadFull(c.br, payload); err != nil {
			return 0, false, nil, err
		}
		for i := range payload {
			payload[i] ^= maskKey[i%4]
		}
	}
	return opcode, fin, payload, nil
}

func (c *wsConn) writeControl(opcode byte, payload []byte) error {
	return c.writeFrame(true, opcode, payload)
}

func (c *wsConn) writeFrame(fin bool, opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	var hdr [10]byte
	b0 := opcode & 0x0f
	if fin {
		b0 |= 0x80
	}
	hdr[0] = b0
	l := len(payload)
	n := 0
	switch {
	case l < 126:
		hdr[1] = byte(l)
		n = 2
	case l <= 0xffff:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(l))
		n = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(l))
		n = 10
	}
	if _, err := c.conn.Write(hdr[:n]); err != nil {
		return err
	}
	if l > 0 {
		if _, err := c.conn.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

// WriteText sends a text frame.
func (c *wsConn) WriteText(b []byte) error { return c.writeFrame(true, 0x1, b) }

// WriteBinary sends a binary frame.
func (c *wsConn) WriteBinary(b []byte) error { return c.writeFrame(true, 0x2, b) }

// WriteJSON marshals v and sends it as a text frame.
func (c *wsConn) WriteJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.WriteText(b)
}

// WritePing sends an empty Ping control frame.
func (c *wsConn) WritePing() error { return c.writeControl(0x9, nil) }

// CloseNormal sends a 1000 (normal closure) close frame and closes the socket.
func (c *wsConn) CloseNormal(reason string) error {
	payload := []byte{0x03, 0xe8} // status code 1000 (big-endian)
	if reason != "" {
		payload = append(payload, reason...)
	}
	_ = c.writeControl(0x8, payload)
	return c.conn.Close()
}

// SetWriteDeadline sets the write deadline on the underlying socket. Setting a
// short deadline also interrupts any stalled in-flight conn.Write holding wmu.
func (c *wsConn) SetWriteDeadline(t time.Time) error { return c.conn.SetWriteDeadline(t) }

// Close closes the underlying connection.
func (c *wsConn) Close() error { return c.conn.Close() }

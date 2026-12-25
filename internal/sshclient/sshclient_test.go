package sshclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// ---------------------------------------------------------------------------
// Fake CTAP2 HID authenticator
// ---------------------------------------------------------------------------

var errFakeClosed = fmt.Errorf("fake hid device closed")

type fakeCred struct {
	id        []byte
	secret    []byte // 32-byte hmac-secret credential secret
	priv      *ecdsa.PrivateKey
	signCount uint32
}

func newFakeCred(t *testing.T) *fakeCred {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 32)
	secret := make([]byte, 32)
	if _, err := rand.Read(id); err != nil {
		t.Fatal(err)
	}
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	return &fakeCred{id: id, secret: secret, priv: priv}
}

// fakeHID implements HIDDevice and a real CTAPHID+CTAP2 authenticator with
// real P-256 ECDH + AES-256-CBC hmac-secret + real ES256 signing.
type fakeHID struct {
	mu     sync.Mutex
	closed bool
	out    chan []byte

	protocol int64
	creds    []*fakeCred

	cid       uint32
	cborBuf   []byte
	cborTotal int
	authPriv  *ecdh.PrivateKey
	touchSent bool
	sendKA    bool
}

func newFakeHID(protocol int64, creds ...*fakeCred) *fakeHID {
	return &fakeHID{
		protocol: protocol,
		creds:    creds,
		out:      make(chan []byte, 128),
		sendKA:   true,
	}
}

func (f *fakeHID) Write(pkt []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return errFakeClosed
	}
	f.process(pkt)
	return nil
}

func (f *fakeHID) Read(pkt []byte) error {
	p, ok := <-f.out
	if !ok {
		return errFakeClosed
	}
	copy(pkt, p)
	return nil
}

func (f *fakeHID) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed {
		f.closed = true
		close(f.out)
	}
	return nil
}

func (f *fakeHID) Path() string { return "fake-hid" }

func (f *fakeHID) enqueue(pkt []byte) {
	f.out <- append([]byte(nil), pkt...)
}

func (f *fakeHID) process(pkt []byte) {
	b4 := pkt[4]
	switch {
	case b4 == ctapHIDInit:
		f.cid = 0xA1B2C3D4
		resp := make([]byte, 64)
		binary.BigEndian.PutUint32(resp[0:4], f.cid)
		resp[4] = ctapHIDInit
		binary.BigEndian.PutUint16(resp[5:7], ctapHIDInitRespLen)
		copy(resp[7:15], pkt[7:15]) // nonce echo
		f.enqueue(resp)
	case b4 == ctapHIDCBOR:
		total := int(binary.BigEndian.Uint16(pkt[5:7]))
		f.cborBuf = f.cborBuf[:0]
		n := ctapHIDInitPayloadLen
		if total < n {
			n = total
		}
		f.cborBuf = append(f.cborBuf, pkt[7:7+n]...)
		f.cborTotal = total
		if len(f.cborBuf) >= total {
			f.dispatch()
		}
	case b4 < 0x80: // continuation frame: byte 4 is the sequence number
		n := ctapHIDContPayloadLen
		if rem := f.cborTotal - len(f.cborBuf); rem < n {
			n = rem
		}
		if n < 0 {
			n = 0
		}
		f.cborBuf = append(f.cborBuf, pkt[5:5+n]...)
		if len(f.cborBuf) >= f.cborTotal {
			f.dispatch()
		}
	}
}

func (f *fakeHID) dispatch() {
	if len(f.cborBuf) == 0 {
		return
	}
	cmd := f.cborBuf[0]
	body := f.cborBuf[1:]
	switch cmd {
	case ctap2GetInfo:
		m := CBORMap{
			{int64(1), CBORArray{"FIDO_2_0"}},
			{int64(2), CBORArray{"hmac-secret"}},
			{int64(6), CBORArray{int64(f.protocol)}},
			{int64(5), int64(1200)},
		}
		f.respond(cborEncode(m))
	case ctap2ClientPin:
		f.handleClientPin(body)
	case ctap2GetAssertion:
		f.handleGetAssertion(body)
	}
}

func (f *fakeHID) respond(resp []byte) {
	total := len(resp)
	pkt := make([]byte, 64)
	binary.BigEndian.PutUint32(pkt[0:4], f.cid)
	pkt[4] = ctapHIDCBOR
	if total <= ctapHIDInitPayloadLen {
		binary.BigEndian.PutUint16(pkt[5:7], uint16(total))
		copy(pkt[7:], resp)
		f.enqueue(pkt)
		return
	}
	binary.BigEndian.PutUint16(pkt[5:7], uint16(total))
	copy(pkt[7:], resp[:ctapHIDInitPayloadLen])
	f.enqueue(pkt)
	resp = resp[ctapHIDInitPayloadLen:]
	var seq byte
	for len(resp) > 0 {
		cont := make([]byte, 64)
		binary.BigEndian.PutUint32(cont[0:4], f.cid)
		cont[4] = seq // sequence number in the CMD byte position
		n := copy(cont[5:], resp)
		resp = resp[n:]
		f.enqueue(cont)
		seq++
	}
}

func (f *fakeHID) handleClientPin(body []byte) {
	v, _, err := cborDecode(body)
	if err != nil {
		f.respond(cborEncode(CBORMap{{int64(1), int64(0x27)}}))
		return
	}
	m, ok := v.(CBORMap)
	if !ok {
		f.respond(cborEncode(CBORMap{{int64(1), int64(0x27)}}))
		return
	}
	sub, _ := m.Int(2)
	if sub != pinSubGetKeyAgreement {
		f.respond(cborEncode(CBORMap{{int64(1), int64(0x27)}}))
		return
	}
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		f.respond(cborEncode(CBORMap{{int64(1), int64(0x27)}}))
		return
	}
	f.authPriv = priv
	resp := CBORMap{{int64(1), coseEC2PublicKey(priv.PublicKey())}}
	f.respond(cborEncode(resp))
}

func (f *fakeHID) handleGetAssertion(body []byte) {
	f.touchSent = false
	if f.sendKA {
		f.touchSent = true
		ka := make([]byte, 64)
		binary.BigEndian.PutUint32(ka[0:4], f.cid)
		ka[4] = ctapHIDKeepAlive
		ka[5] = 0 // BCNTH = 0
		ka[6] = 1 // BCNTL = 1 (DATA length)
		ka[7] = ctapHIDKeepAliveUpNeed
		f.enqueue(ka)
	}

	m, _, err := cborDecode(body)
	if err != nil {
		f.respond(cborEncode(CBORMap{{int64(1), int64(0x27)}}))
		return
	}
	m2, ok := m.(CBORMap)
	if !ok {
		f.respond(cborEncode(CBORMap{{int64(1), int64(0x27)}}))
		return
	}
	rpID, _ := m2.Str(1)
	clientDataHash, _ := m2.Bytes(2)
	allow, _ := m2.Array(3)
	ext, _ := m2.Map(4)
	hmacSec, _ := ext.Map("hmac-secret")
	platformCOSE, _ := hmacSec.Map(1)
	saltEnc, _ := hmacSec.Bytes(2)
	saltAuth, _ := hmacSec.Bytes(3)
	protocol, _ := hmacSec.Int(4)

	platformPub, err := parseCOSEEC2Key(platformCOSE)
	if err != nil {
		f.respond(cborEncode(CBORMap{{int64(1), int64(0x27)}}))
		return
	}
	if f.authPriv == nil {
		f.respond(cborEncode(CBORMap{{int64(1), int64(0x27)}}))
		return
	}
	ecdhX, err := f.authPriv.ECDH(platformPub)
	if err != nil {
		f.respond(cborEncode(CBORMap{{int64(1), int64(0x27)}}))
		return
	}
	aesKey, hmacKey, err := derivePinKeys(protocol, ecdhX)
	if err != nil {
		f.respond(cborEncode(CBORMap{{int64(1), int64(0x27)}}))
		return
	}
	if !hmac.Equal(pinAuth(protocol, hmacKey, saltEnc), saltAuth) {
		f.respond(cborEncode(CBORMap{{int64(1), int64(0x27)}}))
		return
	}
	salt1, err := pinDecrypt(protocol, aesKey, saltEnc)
	if err != nil {
		f.respond(cborEncode(CBORMap{{int64(1), int64(0x27)}}))
		return
	}

	for _, entry := range allow {
		em, ok := entry.(CBORMap)
		if !ok {
			continue
		}
		id, _ := em.Bytes("id")
		cred := f.findCred(id)
		if cred == nil {
			continue
		}
		prf := hmacSHA256(cred.secret, salt1)
		encOut, err := pinEncrypt(protocol, aesKey, prf)
		if err != nil {
			f.respond(cborEncode(CBORMap{{int64(1), int64(0x27)}}))
			return
		}

		rpIDHash := sha256.Sum256([]byte(rpID))
		cred.signCount++
		authData := make([]byte, 37)
		copy(authData[0:32], rpIDHash[:])
		authData[32] = 0x01 | 0x80 // UP + ED
		binary.BigEndian.PutUint32(authData[33:37], cred.signCount)
		authData = append(authData, cborEncode(CBORMap{{"hmac-secret", encOut}})...)

		signed := append(append([]byte(nil), authData...), clientDataHash...)
		digest := sha256.Sum256(signed)
		sig, err := ecdsa.SignASN1(rand.Reader, cred.priv, digest[:])
		if err != nil {
			f.respond(cborEncode(CBORMap{{int64(1), int64(0x27)}}))
			return
		}
		resp := CBORMap{
			{int64(1), CBORMap{{"id", cred.id}, {"type", "public-key"}}},
			{int64(2), authData},
			{int64(3), sig},
		}
		f.respond(cborEncode(resp))
		return
	}

	// No credential on this device for this allowList.
	f.respond(cborEncode(CBORMap{{int64(1), int64(ctap2NoCredentials)}}))
}

func (f *fakeHID) findCred(id []byte) *fakeCred {
	for _, c := range f.creds {
		if bytes.Equal(c.id, id) {
			return c
		}
	}
	return nil
}

func hmacSHA256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// ---------------------------------------------------------------------------
// CBOR
// ---------------------------------------------------------------------------

func TestCBORRoundTrip(t *testing.T) {
	in := CBORMap{
		{int64(1), "rp"},
		{int64(2), []byte{1, 2, 3}},
		{int64(3), CBORArray{"a", "b"}},
		{int64(4), CBORMap{{int64(-1), int64(1)}, {int64(-2), []byte{9}}}},
		{int64(5), CBORMap{{"up", true}}},
	}
	enc := cborEncode(in)
	v, rest, err := cborDecode(enc)
	if err != nil {
		t.Fatal(err)
	}
	if len(rest) != 0 {
		t.Fatalf("trailing bytes: %x", rest)
	}
	m, ok := v.(CBORMap)
	if !ok {
		t.Fatalf("not a map: %T", v)
	}
	if s, _ := m.Str(1); s != "rp" {
		t.Errorf("key 1 = %q", s)
	}
	if b, _ := m.Bytes(2); !bytes.Equal(b, []byte{1, 2, 3}) {
		t.Errorf("key 2 = %v", b)
	}
}

func TestCBORCanonicalKeyOrder(t *testing.T) {
	// -1, -2, -3 must sort in canonical order -1, -2, -3 (major type 1),
	// and non-negative keys (major type 0) must precede them.
	m := CBORMap{
		{int64(-3), int64(3)},
		{int64(1), int64(1)},
		{int64(-1), int64(1)},
		{int64(3), int64(3)},
		{int64(-2), int64(2)},
	}
	got := cborEncode(m)
	// a5 01 01 03 03 20 01 21 02 22 03
	want := []byte{0xa5, 0x01, 0x01, 0x03, 0x03, 0x20, 0x01, 0x21, 0x02, 0x22, 0x03}
	if !bytes.Equal(got, want) {
		t.Errorf("canonical encoding = %x, want %x", got, want)
	}
}

// ---------------------------------------------------------------------------
// WebSocket client
// ---------------------------------------------------------------------------

type wsTestServer struct {
	t    *testing.T
	url  string
	ln   net.Listener
	done chan error
}

func newWSTestServer(t *testing.T, serve func(*bufio.ReadWriter, *http.Request) error) *wsTestServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &wsTestServer{t: t, url: "http://" + ln.Addr().String(), ln: ln, done: make(chan error, 1)}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			s.done <- err
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		req, err := http.ReadRequest(br)
		if err != nil {
			s.done <- err
			return
		}
		rw := bufio.NewReadWriter(br, bufio.NewWriter(conn))
		s.done <- serve(rw, req)
	}()
	return s
}

func wsAccept(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

func writeServerFrame(w *bufio.Writer, fin bool, opcode byte, payload []byte) error {
	b0 := opcode
	if fin {
		b0 |= 0x80
	}
	if err := w.WriteByte(b0); err != nil {
		return err
	}
	switch {
	case len(payload) < 126:
		if err := w.WriteByte(byte(len(payload))); err != nil {
			return err
		}
	case len(payload) <= 0xFFFF:
		if err := w.WriteByte(126); err != nil {
			return err
		}
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], uint16(len(payload)))
		if _, err := w.Write(b[:]); err != nil {
			return err
		}
	default:
		if err := w.WriteByte(127); err != nil {
			return err
		}
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(len(payload)))
		if _, err := w.Write(b[:]); err != nil {
			return err
		}
	}
	if _, err := w.Write(payload); err != nil {
		return err
	}
	return w.Flush()
}

func readClientFrame(br *bufio.Reader) (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(br, hdr[:]); err != nil {
		return
	}
	fin = hdr[0]&0x80 != 0
	opcode = hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	l := uint64(hdr[1] & 0x7f)
	switch l {
	case 126:
		var b [2]byte
		if _, err = io.ReadFull(br, b[:]); err != nil {
			return
		}
		l = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err = io.ReadFull(br, b[:]); err != nil {
			return
		}
		l = binary.BigEndian.Uint64(b[:])
	}
	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(br, mask[:]); err != nil {
			return
		}
	}
	payload = make([]byte, l)
	if _, err = io.ReadFull(br, payload); err != nil {
		return
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
	}
	return
}

func TestWSURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"https://example.com/path", "wss://example.com:443/path"},
		{"http://example.com/path", "ws://example.com:80/path"},
		{"https://example.com:8443/path", "wss://example.com:8443/path"},
		{"http://example.com:8080", "ws://example.com:8080"},
	}
	for _, c := range cases {
		got, err := WSURL(c.in)
		if err != nil {
			t.Fatalf("WSURL(%q): %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("WSURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestWSClientEchoAndAuth(t *testing.T) {
	var gotAuth, gotKey string
	srv := newWSTestServer(t, func(rw *bufio.ReadWriter, req *http.Request) error {
		gotAuth = req.Header.Get("Authorization")
		gotKey = req.Header.Get("Sec-WebSocket-Key")
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", wsAccept(gotKey))
		if err := rw.Flush(); err != nil {
			return err
		}
		_, op, payload, err := readClientFrame(rw.Reader)
		if err != nil {
			return err
		}
		if op != opBinary || string(payload) != "hello" {
			return fmt.Errorf("server got op=%d payload=%q", op, payload)
		}
		if err := writeServerFrame(rw.Writer, true, opBinary, payload); err != nil {
			return err
		}
		// wait for close frame
		_, _, _, err = readClientFrame(rw.Reader)
		return err
	})

	conn, err := Dial(context.Background(), srv.url, "Bearer id.secret")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.WriteBinary([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	op, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if op != opBinary || string(data) != "hello" {
		t.Fatalf("client got op=%d payload=%q", op, data)
	}
	_ = conn.CloseFrame()
	if err := <-srv.done; err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer id.secret" {
		t.Errorf("auth header = %q", gotAuth)
	}
}

func TestWSClientFragmentation(t *testing.T) {
	srv := newWSTestServer(t, func(rw *bufio.ReadWriter, req *http.Request) error {
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", wsAccept(req.Header.Get("Sec-WebSocket-Key")))
		rw.Flush()
		if err := writeServerFrame(rw.Writer, false, opBinary, []byte("hel")); err != nil {
			return err
		}
		if err := writeServerFrame(rw.Writer, true, opContinuation, []byte("lo world")); err != nil {
			return err
		}
		// wait for client close
		_, _, _, err := readClientFrame(rw.Reader)
		return err
	})
	conn, err := Dial(context.Background(), srv.url, "")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	op, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if op != opBinary || string(data) != "hello world" {
		t.Fatalf("got op=%d payload=%q", op, data)
	}
	_ = conn.CloseFrame()
	if err := <-srv.done; err != nil {
		t.Fatal(err)
	}
}

func TestWSClientPingPong(t *testing.T) {
	srv := newWSTestServer(t, func(rw *bufio.ReadWriter, req *http.Request) error {
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", wsAccept(req.Header.Get("Sec-WebSocket-Key")))
		rw.Flush()
		if err := writeServerFrame(rw.Writer, true, opPing, []byte("p")); err != nil {
			return err
		}
		// read the pong
		fin, op, payload, err := readClientFrame(rw.Reader)
		if err != nil {
			return err
		}
		if !fin || op != opPong || string(payload) != "p" {
			return fmt.Errorf("expected pong, got fin=%v op=%d payload=%q", fin, op, payload)
		}
		// send close and read the echoed close
		if err := writeServerFrame(rw.Writer, true, opClose, nil); err != nil {
			return err
		}
		_, _, _, err = readClientFrame(rw.Reader)
		return err
	})
	conn, err := Dial(context.Background(), srv.url, "")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// ReadMessage processes the ping (auto-replying pong) then returns io.EOF on close.
	if _, _, err := conn.ReadMessage(); err != io.EOF {
		t.Fatalf("expected io.EOF, got %v", err)
	}
	if err := <-srv.done; err != nil {
		t.Fatal(err)
	}
}

func TestWSClientCloseEOF(t *testing.T) {
	srv := newWSTestServer(t, func(rw *bufio.ReadWriter, req *http.Request) error {
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", wsAccept(req.Header.Get("Sec-WebSocket-Key")))
		rw.Flush()
		if err := writeServerFrame(rw.Writer, true, opClose, nil); err != nil {
			return err
		}
		// read the echoed close
		_, _, _, err := readClientFrame(rw.Reader)
		return err
	})
	conn, err := Dial(context.Background(), srv.url, "")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = conn.ReadMessage()
	if err != io.EOF {
		t.Fatalf("expected io.EOF, got %v", err)
	}
	if err := <-srv.done; err != nil {
		t.Fatal(err)
	}
}

func TestWSClientHTTPError423(t *testing.T) {
	srv := newWSTestServer(t, func(rw *bufio.ReadWriter, req *http.Request) error {
		body := `{"code":"pod_locked","pod_id":"p1","slug":"mypod","unlock_url":"https://x/?unlock=mypod"}`
		fmt.Fprintf(rw, "HTTP/1.1 423 Locked\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
		return rw.Flush()
	})
	_, err := Dial(context.Background(), srv.url, "")
	if err == nil {
		t.Fatal("expected error")
	}
	he, ok := err.(*HTTPError)
	if !ok {
		t.Fatalf("expected *HTTPError, got %T", err)
	}
	if he.StatusCode != 423 {
		t.Errorf("status = %d", he.StatusCode)
	}
	locked, ok := he.PodLockedInfo()
	if !ok {
		t.Fatal("PodLockedInfo failed")
	}
	if locked.Slug != "mypod" || locked.PodID != "p1" || locked.UnlockURL == "" {
		t.Errorf("locked = %+v", locked)
	}
	_ = <-srv.done
}

func TestWSClientHTTPError403(t *testing.T) {
	srv := newWSTestServer(t, func(rw *bufio.ReadWriter, req *http.Request) error {
		fmt.Fprintf(rw, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return rw.Flush()
	})
	_, err := Dial(context.Background(), srv.url, "")
	he, ok := err.(*HTTPError)
	if !ok || he.StatusCode != 403 {
		t.Fatalf("expected 403 *HTTPError, got %T %v", err, err)
	}
	if _, ok := he.PodLockedInfo(); ok {
		t.Error("403 should not parse as pod_locked")
	}
	_ = <-srv.done

	withJSON := &HTTPError{
		StatusCode: 403,
		Status:     "403 Forbidden",
		Body:       []byte(`{"error":"SSH access is not enabled for this Pod. Enable it in Pod Settings.","code":"ssh_disabled"}`),
	}
	if got := withJSON.Error(); !strings.Contains(got, "SSH access is not enabled for this Pod") {
		t.Errorf("HTTPError.Error() did not surface JSON error message: %q", got)
	}
}

func TestWSWriteChunking(t *testing.T) {
	var total int
	srv := newWSTestServer(t, func(rw *bufio.ReadWriter, req *http.Request) error {
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", wsAccept(req.Header.Get("Sec-WebSocket-Key")))
		rw.Flush()
		for {
			_, op, payload, err := readClientFrame(rw.Reader)
			if err != nil {
				return nil // client closed
			}
			if op == opClose {
				return nil
			}
			total += len(payload)
		}
	})
	conn, err := Dial(context.Background(), srv.url, "")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	big := bytes.Repeat([]byte("x"), WriteChunkSize*3+123)
	if err := conn.WriteBinaryChunked(big, WriteChunkSize); err != nil {
		t.Fatal(err)
	}
	_ = conn.CloseFrame()
	<-srv.done
	if total != len(big) {
		t.Fatalf("server received %d bytes, want %d", total, len(big))
	}
}

// ---------------------------------------------------------------------------
// CTAP2 + hmac-secret (protocol 1 & 2)
// ---------------------------------------------------------------------------

func TestCTAPHIDInit(t *testing.T) {
	f := newFakeHID(1)
	hid, err := newCTAPHID(f)
	if err != nil {
		t.Fatal(err)
	}
	if hid.cid != 0xA1B2C3D4 {
		t.Fatalf("cid = %x", hid.cid)
	}
}

func runAssertion(t *testing.T, protocol int64) (*AssertionResult, *fakeCred, *fakeHID, string, string, []byte) {
	t.Helper()
	cred := newFakeCred(t)
	f := newFakeHID(protocol, cred)

	challengeRaw := make([]byte, 32)
	rand.Read(challengeRaw)
	challenge := b64url(challengeRaw)
	rpID := "ratchet.d.rymcg.tech"
	origin := "https://" + rpID

	prfSalt := make([]byte, 32)
	rand.Read(prfSalt)
	ctapSalt := sha256.Sum256(append([]byte("WebAuthn PRF\x00"), prfSalt...))

	group := []UnlockCredential{{
		CredentialID:     b64url(cred.id),
		PRFSalt:          b64url(prfSalt),
		CTAPSalt:         b64url(ctapSalt[:]),
		UserVerification: "discouraged",
	}}

	var touches int
	res, err := assertOnDevice(context.Background(), f, challenge, rpID, origin, group, func() {
		touches++
	})
	if err != nil {
		t.Fatalf("assertOnDevice: %v", err)
	}
	if touches != 1 {
		t.Errorf("touch callback fired %d times, want 1", touches)
	}
	if len(res.PRFOutput) != 32 {
		t.Fatalf("prf output = %d bytes", len(res.PRFOutput))
	}
	return res, cred, f, challenge, origin, ctapSalt[:]
}

func TestCTAP2AssertionProtocol1(t *testing.T) {
	runAssertion(t, 1)
}

func TestCTAP2AssertionProtocol2(t *testing.T) {
	runAssertion(t, 2)
}

func TestCTAP2NoCredentials(t *testing.T) {
	cred := newFakeCred(t)
	other := newFakeCred(t)
	// device holds `cred`; we ask for `other`.
	f := newFakeHID(1, cred)

	challenge := b64url(make([]byte, 32))
	salt := sha256.Sum256(nil)
	group := []UnlockCredential{{
		CredentialID: b64url(other.id),
		PRFSalt:      b64url(make([]byte, 32)),
		CTAPSalt:     b64url(salt[:]),
	}}
	_, err := assertOnDevice(context.Background(), f, challenge, "rp", "https://rp", group, nil)
	if !isNoCredentialsErr(err) {
		t.Fatalf("expected ErrNoCredentials, got %v", err)
	}
}

func TestCTAP2MultiGroup(t *testing.T) {
	// Two groups with different ctap_salt; the first group is not on the device,
	// the second succeeds.
	credA := newFakeCred(t)
	credB := newFakeCred(t)
	f := newFakeHID(1, credB) // device only holds credB

	challenge := b64url(make([]byte, 32))
	rpID := "ratchet.d.rymcg.tech"
	origin := "https://" + rpID
	saltA := sha256.Sum256([]byte("saltA"))
	saltB := sha256.Sum256([]byte("saltB"))
	groups := [][]UnlockCredential{
		{{CredentialID: b64url(credA.id), CTAPSalt: b64url(saltA[:])}},
		{{CredentialID: b64url(credB.id), CTAPSalt: b64url(saltB[:])}},
	}

	res, err := assertWithDevices(context.Background(), challenge, rpID, origin, groups, []HIDDevice{f}, nil)
	if err != nil {
		t.Fatalf("assertWithDevices: %v", err)
	}
	if !bytes.Equal(res.CredentialID, credB.id) {
		t.Errorf("got credential %x, want credB", res.CredentialID)
	}
}

// ---------------------------------------------------------------------------
// End-to-end cryptographic interop with Ratchet's real vault verifier
// ---------------------------------------------------------------------------

func TestVaultInterop(t *testing.T) {
	for _, protocol := range []int64{1, 2} {
		t.Run(fmt.Sprintf("protocol%d", protocol), func(t *testing.T) {
			res, cred, _, challenge, origin, salt1 := runAssertion(t, protocol)
			rpID := "ratchet.d.rymcg.tech"
			user := "user@example.com"
			credIDB64 := b64url(cred.id)

			// Ground-truth PRF output from the authenticator's secret + the
			// exact ctap_salt used for the assertion.
			groundPRF := hmacSHA256(cred.secret, salt1)

			// The client must have recovered the exact same PRF output.
			if !bytes.Equal(res.PRFOutput, groundPRF) {
				t.Fatalf("client PRF output does not match authenticator ground truth")
			}

			// Wrap a real vault private key under the ground-truth PRF output.
			vaultPriv, _, err := vault.GenerateVaultKeypair()
			if err != nil {
				t.Fatal(err)
			}
			wrapped, err := vault.WrapVaultKeyWithPRF(vaultPriv, user, credIDB64, b64url(groundPRF))
			if err != nil {
				t.Fatal(err)
			}

			// Unwrap using the client's recovered PRF output.
			unwrapped, err := vault.UnwrapVaultKeyWithPRF(user, credIDB64, b64url(res.PRFOutput), wrapped)
			if err != nil {
				t.Fatalf("UnwrapVaultKeyWithPRF: %v", err)
			}
			if !bytes.Equal(unwrapped, vaultPriv) {
				t.Fatalf("unwrapped vault key mismatch")
			}

			// Verify the assertion with the real verifier.
			pkix, err := x509.MarshalPKIXPublicKey(&cred.priv.PublicKey)
			if err != nil {
				t.Fatal(err)
			}
			stored := model.WebAuthnCredential{
				CredentialIDB64:  credIDB64,
				PublicKeyAlg:     -7,
				PublicKeyB64:     base64.StdEncoding.EncodeToString(pkix),
				UserVerification: "discouraged",
			}
			payload := model.WebAuthnAssertionPayload{
				ID:                b64url(res.CredentialID),
				RawID:             b64url(res.CredentialID),
				Type:              "public-key",
				ClientDataJSON:    b64url(res.ClientDataJSON),
				AuthenticatorData: b64url(res.AuthData),
				Signature:         b64url(res.Signature),
			}
			if _, _, err := vault.VerifyAssertionWithFlags(challenge, rpID, []string{origin}, stored, payload); err != nil {
				t.Fatalf("VerifyAssertionWithFlags: %v", err)
			}
		})
	}
}

func TestBuildClientDataJSON(t *testing.T) {
	got := string(buildClientDataJSON("chal", "https://rp"))
	var m map[string]any
	if err := json.Unmarshal([]byte(got), &m); err != nil {
		t.Fatal(err)
	}
	if m["type"] != "webauthn.get" || m["challenge"] != "chal" || m["origin"] != "https://rp" || m["crossOrigin"] != false {
		t.Fatalf("clientDataJSON = %s", got)
	}
}

func TestGroupCredentialsBySalt(t *testing.T) {
	creds := []UnlockCredential{
		{CredentialID: "a", CTAPSalt: "s1"},
		{CredentialID: "b", CTAPSalt: "s2"},
		{CredentialID: "c", CTAPSalt: "s1"},
		{CredentialID: "d", PRFSalt: "p3"},
	}
	groups := groupCredentialsBySalt(creds)
	if len(groups) != 3 {
		t.Fatalf("groups = %d, want 3", len(groups))
	}
	if len(groups[0]) != 2 || groups[0][0].CredentialID != "a" || groups[0][1].CredentialID != "c" {
		t.Errorf("group 0 = %+v", groups[0])
	}
	if len(groups[2]) != 1 || groups[2][0].CredentialID != "d" {
		t.Errorf("group 2 = %+v", groups[2])
	}
}

// ---------------------------------------------------------------------------
// Config, ssh-login, ssh-config
// ---------------------------------------------------------------------------

func TestNormalizeServerURL(t *testing.T) {
	if got := NormalizeServerURL("https://x.example/"); got != "https://x.example" {
		t.Errorf("got %q", got)
	}
}

func TestConfigSaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ratchet", "ssh.json")
	cfg := &Config{ServerURL: "https://s", ClientID: "id", ClientSecret: "sec", User: "u", RPID: "rp", Origin: "https://rp"}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("file mode = %o, want 600", fi.Mode().Perm())
	}
	di, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if di.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %o, want 700", di.Mode().Perm())
	}
	got, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.ClientID != "id" || got.ClientSecret != "sec" || got.ServerURL != "https://s" {
		t.Errorf("loaded = %+v", got)
	}
}

func TestRegisterClient(t *testing.T) {
	var gotBody RegisterRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ssh/client/register" {
			t.Errorf("path = %s", r.URL.Path)
		}
		json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"client_id":"cid","client_secret":"csec","user":"u","server_url":"https://srv/","rp_id":"rp","origin":"https://rp","key_added":true}`)
	}))
	defer srv.Close()

	cfg, keyAdded, err := RegisterClient(context.Background(), srv.URL+"/", "code123", "ws", "ssh-ed25519 AAAA", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !keyAdded {
		t.Error("key_added should be true")
	}
	if cfg.ClientID != "cid" || cfg.ClientSecret != "csec" || cfg.User != "u" {
		t.Errorf("cfg = %+v", cfg)
	}
	if cfg.ServerURL != "https://srv" {
		t.Errorf("server url not normalized: %q", cfg.ServerURL)
	}
	if gotBody.PairCode != "code123" || gotBody.Name != "ws" || gotBody.SSHPublicKey != "ssh-ed25519 AAAA" {
		t.Errorf("body = %+v", gotBody)
	}
}

func TestSSHConfigBlock(t *testing.T) {
	out := SSHConfigBlock(".ratchet", "ratchet")
	for _, want := range []string{
		"Host *.ratchet\n",
		"  User ratchet\n",
		"  ProxyCommand ratchet ssh-proxy %h\n",
		"  ControlMaster auto\n",
		"  ControlPath ~/.ssh/cm-ratchet-%r@%h:%p\n",
		"  ControlPersist 5m\n",
		"  ServerAliveInterval 30\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// ---------------------------------------------------------------------------
// Browser fallback polling
// ---------------------------------------------------------------------------

func TestBrowserUnlockPolling(t *testing.T) {
	old := browserPollInterval
	browserPollInterval = 10 * time.Millisecond
	defer func() { browserPollInterval = old }()

	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls < 3 {
			fmt.Fprint(w, `{"slug":"mypod","locked":true}`)
			return
		}
		fmt.Fprint(w, `{"slug":"mypod","locked":false}`)
	}))
	defer srv.Close()

	cfg := &Config{ServerURL: srv.URL, Origin: srv.URL}
	var stderr bytes.Buffer
	if err := cfg.browserUnlock(context.Background(), "mypod", "", &stderr); err != nil {
		t.Fatal(err)
	}
	if calls < 3 {
		t.Errorf("status polled %d times, want >= 3", calls)
	}
	if !strings.Contains(stderr.String(), srv.URL) {
		t.Errorf("stderr should contain unlock URL: %q", stderr.String())
	}
}

// ---------------------------------------------------------------------------
// Proxy: 423 -> unlock -> retry -> bidirectional pipe
// ---------------------------------------------------------------------------

func TestProxy423UnlockRetry(t *testing.T) {
	cred := newFakeCred(t)
	challenge := b64url(make([]byte, 32))

	var mu sync.Mutex
	unlocked := false
	unlockCalls := 0
	ctapSalt := sha256.Sum256(nil)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/ssh/pods/mypod/unlock/begin":
			credOut := map[string]any{
				"credential_id": b64url(cred.id),
				"prf_salt":      b64url(make([]byte, 32)),
				"ctap_salt":     b64url(ctapSalt[:]),
			}
			json.NewEncoder(w).Encode(map[string]any{
				"challenge_id": "chal1",
				"challenge":    challenge,
				"rp_id":        "ratchet.d.rymcg.tech",
				"origin":       srv.URL,
				"credentials":  []any{credOut},
			})
		case r.URL.Path == "/api/ssh/pods/mypod/unlock/finish":
			mu.Lock()
			unlocked = true
			unlockCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{}`)
		case r.URL.Path == "/api/ssh/pods/mypod/connect":
			mu.Lock()
			isUnlocked := unlocked
			mu.Unlock()
			if !isUnlocked {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusLocked)
				fmt.Fprintf(w, `{"code":"pod_locked","pod_id":"p1","slug":"mypod","unlock_url":"%s/?unlock=mypod"}`, srv.URL)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("no hijacker")
				return
			}
			conn, brw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			key := r.Header.Get("Sec-WebSocket-Key")
			fmt.Fprintf(brw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", wsAccept(key))
			brw.Flush()
			for {
				fin, op, payload, err := readClientFrame(brw.Reader)
				if err != nil {
					return
				}
				if op == opClose {
					writeServerFrame(brw.Writer, true, opClose, nil)
					return
				}
				_ = fin
				writeServerFrame(brw.Writer, true, opBinary, payload)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Inject the fake HID device into the native unlock path.
	oldEnum := enumerateHID
	enumerateHID = func() ([]HIDDevice, error) { return []HIDDevice{newFakeHID(1, cred)}, nil }
	defer func() { enumerateHID = oldEnum }()

	cfg := &Config{ServerURL: srv.URL, ClientID: "cid", ClientSecret: "csec", User: "u", RPID: "ratchet.d.rymcg.tech", Origin: srv.URL}
	cfgPath := filepath.Join(t.TempDir(), "ssh.json")
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	err := RunProxy(context.Background(), "mypod.ratchet", ProxyOptions{
		ConfigPath: cfgPath,
		UnlockMode: "hid",
		Stdin:      strings.NewReader("hello pod"),
		Stdout:     &stdout,
		Stderr:     &stderr,
	})
	if err != nil {
		t.Fatalf("RunProxy: %v", err)
	}
	if stdout.String() != "hello pod" {
		t.Errorf("stdout = %q, want %q", stdout.String(), "hello pod")
	}
	mu.Lock()
	wasUnlocked := unlocked
	n := unlockCalls
	mu.Unlock()
	if !wasUnlocked || n != 1 {
		t.Errorf("unlocked=%v calls=%d", wasUnlocked, n)
	}
}

func TestBridgeTextFrameNotLeakedToStdout(t *testing.T) {
	srv := newWSTestServer(t, func(rw *bufio.ReadWriter, req *http.Request) error {
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", wsAccept(req.Header.Get("Sec-WebSocket-Key")))
		rw.Flush()
		if err := writeServerFrame(rw.Writer, true, opText, []byte(`{"type":"error","message":"pod locked again"}`)); err != nil {
			return err
		}
		if err := writeServerFrame(rw.Writer, true, opBinary, []byte("ssh-binary-data")); err != nil {
			return err
		}
		if err := writeServerFrame(rw.Writer, true, opClose, nil); err != nil {
			return err
		}
		_, _, _, err := readClientFrame(rw.Reader)
		return err
	})

	conn, err := Dial(context.Background(), srv.url, "")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	var stdout, stderr bytes.Buffer
	if err := bridge(conn, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if err := <-srv.done; err != nil {
		t.Fatal(err)
	}

	if stdout.String() != "ssh-binary-data" {
		t.Errorf("stdout = %q, want exactly %q (no text frame leakage)", stdout.String(), "ssh-binary-data")
	}
	if !strings.Contains(stderr.String(), "pod locked again") {
		t.Errorf("stderr should contain the text-frame message: %q", stderr.String())
	}
}

func TestPodSlug(t *testing.T) {
	cases := []struct{ in, want string }{
		{"mypod.ratchet", "mypod"},
		{"user@mypod.ratchet", "mypod"},
		{"mypod", "mypod"},
		{"  mypod.ratchet  ", "mypod"},
	}
	for _, c := range cases {
		if got := PodSlug(c.in); got != c.want {
			t.Errorf("PodSlug(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// ---------------------------------------------------------------------------
// fido2-assert output parsing
// ---------------------------------------------------------------------------

func TestParseFIDO2AssertOutput(t *testing.T) {
	credID := []byte("credential-id-bytes")
	authData := bytes.Repeat([]byte{0xAB}, 40)
	authData[32] = 0x81
	sig := []byte("sig")
	prf := bytes.Repeat([]byte{0x42}, 32)
	raw := map[string]any{
		"id":                 b64url(credID),
		"raw_id":             b64url(credID),
		"client_data_json":   b64url([]byte(`{"type":"webauthn.get"}`)),
		"authenticator_data": b64url(authData),
		"signature":          b64url(sig),
		"prf_output":         b64url(prf),
	}
	b, _ := json.Marshal(raw)
	res, err := parseFIDO2AssertOutput(b, "chal", "https://rp")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(res.CredentialID, credID) || !bytes.Equal(res.Signature, sig) || !bytes.Equal(res.PRFOutput, prf) {
		t.Errorf("parsed incorrectly")
	}
	if string(res.ClientDataJSON) != `{"type":"webauthn.get"}` {
		t.Errorf("clientDataJSON = %q", res.ClientDataJSON)
	}
}

// TestAPIRequestsStayWithTheServer: a request with the client's secret, and a body that can
// unlock a Pod, goes to no server that the configured one redirects to.
func TestAPIRequestsStayWithTheServer(t *testing.T) {
	var got []string
	away := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
	}))
	defer away.Close()
	code, to := 0, ""
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved" {
			got = append(got, "home "+r.Header.Get("Authorization"))
			_, _ = w.Write([]byte("{}"))
			return
		}
		http.Redirect(w, r, to, code)
	}))
	defer home.Close()
	cfg := &Config{ServerURL: home.URL, ClientID: "id", ClientSecret: "secret"}
	for _, code = range []int{301, 302, 303, 307, 308} {
		for _, to = range []string{away.URL + "/x", strings.Replace(away.URL, "127.0.0.1", "localhost", 1)} {
			_, statusErr := cfg.podStatus(t.Context(), "pod")
			for _, err := range []error{statusErr, cfg.finishUnlock(t.Context(), "pod", &AssertionResult{}, "c")} {
				if err == nil || !strings.Contains(err.Error(), "redirects to another server") {
					t.Errorf("%d to %s: %v", code, to, err)
				}
			}
		}
		if len(got) != 0 {
			t.Errorf("%d: sent %q", code, got)
		}
		to = "/moved"
		if _, err := cfg.podStatus(t.Context(), "pod"); err != nil || len(got) != 1 || got[0] != "home Bearer id.secret" {
			t.Errorf("%d on the same server: %v, sent %q", code, err, got)
		}
		got = nil
	}
}

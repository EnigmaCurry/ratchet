package tlsutil

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	proxyV2Sig = []byte{0x0D, 0x0A, 0x0D, 0x0A, 0x00, 0x0D, 0x0A, 0x51, 0x55, 0x49, 0x54, 0x0A}
	proxyV1Sig = []byte("PROXY ")
)

// ParseTrustedCIDRs parses comma-separated CIDRs or bare IP literals (promoted
// to /32 or /128) into []*net.IPNet.
func ParseTrustedCIDRs(cidrs []string) ([]*net.IPNet, error) {
	var nets []*net.IPNet
	for _, raw := range cidrs {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if strings.Contains(s, "/") {
			_, ipnet, err := net.ParseCIDR(s)
			if err != nil {
				return nil, fmt.Errorf("invalid trusted CIDR %q: %w", s, err)
			}
			nets = append(nets, ipnet)
			continue
		}
		ip := net.ParseIP(s)
		if ip == nil {
			return nil, fmt.Errorf("invalid trusted IP %q", s)
		}
		if v4 := ip.To4(); v4 != nil {
			nets = append(nets, &net.IPNet{IP: v4, Mask: net.CIDRMask(32, 32)})
		} else {
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(128, 128)})
		}
	}
	return nets, nil
}

// ProxyProtoListener wraps a net.Listener and decodes HAProxy PROXY Protocol
// v1/v2 headers ONLY from connections whose peer IP belongs to trustedNets.
// Untrusted peers bypass PROXY Protocol parsing completely so external clients
// can never spoof their IP address.
type ProxyProtoListener struct {
	net.Listener
	trustedNets []*net.IPNet
	readTimeout time.Duration
}

// NewProxyProtoListener wraps inner with trusted-CIDR PROXY Protocol v1/v2
// support. It must wrap the raw TCP listener OUTSIDE tls.NewListener so the
// PROXY header is stripped before the TLS handshake begins.
func NewProxyProtoListener(inner net.Listener, trustedCIDRs []string) (*ProxyProtoListener, error) {
	nets, err := ParseTrustedCIDRs(trustedCIDRs)
	if err != nil {
		return nil, err
	}
	return &ProxyProtoListener{
		Listener:    inner,
		trustedNets: nets,
		readTimeout: 5 * time.Second,
	}, nil
}

func (l *ProxyProtoListener) isTrusted(addr net.Addr) bool {
	if len(l.trustedNets) == 0 || addr == nil {
		return false
	}
	host := addr.String()
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		return false
	}
	for _, n := range l.trustedNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// Accept waits for the next connection and, if the peer is in trustedNets,
// wraps it with lazy PROXY Protocol v1/v2 decoding before the first Read/RemoteAddr.
func (l *ProxyProtoListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if !l.isTrusted(conn.RemoteAddr()) {
		return conn, nil
	}
	return l.wrapTrusted(conn), nil
}

func (l *ProxyProtoListener) wrapTrusted(conn net.Conn) net.Conn {
	pc := &proxyProtoConn{
		Conn:        conn,
		br:          bufio.NewReaderSize(conn, 512),
		readTimeout: l.readTimeout,
		remoteAddr:  conn.RemoteAddr(),
		localAddr:   conn.LocalAddr(),
	}
	// Parse immediately on Accept? Doing it in a non-blocking lazy sync.Once
	// inside Read/RemoteAddr avoids blocking Accept() for other connections
	// if one trusted peer stalls before sending bytes!
	return pc
}

type proxyProtoConn struct {
	net.Conn
	br          *bufio.Reader
	readTimeout time.Duration

	mu         sync.Mutex
	initDone   bool
	initErr    error
	remoteAddr net.Addr
	localAddr  net.Addr
}

func (c *proxyProtoConn) ensureParsed() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.initDone {
		return c.initErr
	}
	c.initDone = true

	if c.readTimeout > 0 {
		_ = c.Conn.SetReadDeadline(time.Now().Add(c.readTimeout))
		defer func() { _ = c.Conn.SetReadDeadline(time.Time{}) }()
	}

	// Peek up to 12 bytes to detect PROXY v2 signature or v1 "PROXY " prefix.
	// If the peer sends fewer bytes (e.g. a tiny non-PROXY payload), handle gracefully.
	peeked, err := c.br.Peek(12)
	if err != nil && len(peeked) < len(proxyV1Sig) {
		if errors.Is(err, io.EOF) && len(peeked) == 0 {
			c.initErr = io.EOF
			return io.EOF
		}
		// Non-PROXY short data: pass through verbatim.
		return nil
	}

	if len(peeked) >= len(proxyV2Sig) && bytes.Equal(peeked[:len(proxyV2Sig)], proxyV2Sig) {
		c.initErr = c.parseV2()
		return c.initErr
	}
	if len(peeked) >= len(proxyV1Sig) && bytes.Equal(peeked[:len(proxyV1Sig)], proxyV1Sig) {
		c.initErr = c.parseV1()
		return c.initErr
	}
	// Trusted peer connected directly without a PROXY header (e.g. local healthcheck/TLS):
	// leave the buffered bytes intact and keep the real TCP RemoteAddr.
	return nil
}

func (c *proxyProtoConn) parseV2() error {
	var hdr [16]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return fmt.Errorf("proxyproto v2 header: %w", err)
	}
	verCmd := hdr[12]
	if verCmd>>4 != 2 {
		return fmt.Errorf("proxyproto v2: invalid version %d", verCmd>>4)
	}
	cmd := verCmd & 0x0F
	famProto := hdr[13]
	addrLen := int(binary.BigEndian.Uint16(hdr[14:16]))
	if addrLen > 4096 {
		return fmt.Errorf("proxyproto v2: payload too large (%d bytes)", addrLen)
	}
	payload := make([]byte, addrLen)
	if addrLen > 0 {
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return fmt.Errorf("proxyproto v2 payload: %w", err)
		}
	}

	switch cmd {
	case 0x0: // LOCAL — keep real TCP peer address
		return nil
	case 0x1: // PROXY
	default:
		return fmt.Errorf("proxyproto v2: unsupported command 0x%x", cmd)
	}

	family := famProto >> 4
	proto := famProto & 0x0F
	switch family {
	case 0x0: // UNSPEC
		return nil
	case 0x1: // AF_INET (IPv4): 4 srcIP + 4 dstIP + 2 srcPort + 2 dstPort = 12 bytes
		if len(payload) < 12 {
			return errors.New("proxyproto v2: truncated IPv4 address block")
		}
		srcIP := make(net.IP, 4)
		dstIP := make(net.IP, 4)
		copy(srcIP, payload[0:4])
		copy(dstIP, payload[4:8])
		srcPort := int(binary.BigEndian.Uint16(payload[8:10]))
		dstPort := int(binary.BigEndian.Uint16(payload[10:12]))
		if proto == 0x2 { // DGRAM
			c.remoteAddr = &net.UDPAddr{IP: srcIP, Port: srcPort}
			c.localAddr = &net.UDPAddr{IP: dstIP, Port: dstPort}
		} else {
			c.remoteAddr = &net.TCPAddr{IP: srcIP, Port: srcPort}
			c.localAddr = &net.TCPAddr{IP: dstIP, Port: dstPort}
		}
		return nil
	case 0x2: // AF_INET6 (IPv6): 16 srcIP + 16 dstIP + 2 srcPort + 2 dstPort = 36 bytes
		if len(payload) < 36 {
			return errors.New("proxyproto v2: truncated IPv6 address block")
		}
		srcIP := make(net.IP, 16)
		dstIP := make(net.IP, 16)
		copy(srcIP, payload[0:16])
		copy(dstIP, payload[16:32])
		srcPort := int(binary.BigEndian.Uint16(payload[32:34]))
		dstPort := int(binary.BigEndian.Uint16(payload[34:36]))
		if proto == 0x2 {
			c.remoteAddr = &net.UDPAddr{IP: srcIP, Port: srcPort}
			c.localAddr = &net.UDPAddr{IP: dstIP, Port: dstPort}
		} else {
			c.remoteAddr = &net.TCPAddr{IP: srcIP, Port: srcPort}
			c.localAddr = &net.TCPAddr{IP: dstIP, Port: dstPort}
		}
		return nil
	case 0x3: // AF_UNIX — ignore
		return nil
	default:
		return fmt.Errorf("proxyproto v2: unsupported address family 0x%x", family)
	}
}

func (c *proxyProtoConn) parseV1() error {
	// Per HAProxy spec, v1 header is at most 107 bytes ending in \r\n.
	var line []byte
	for len(line) < 108 {
		b, err := c.br.ReadByte()
		if err != nil {
			return fmt.Errorf("proxyproto v1 read: %w", err)
		}
		line = append(line, b)
		if len(line) >= 2 && line[len(line)-2] == '\r' && line[len(line)-1] == '\n' {
			break
		}
	}
	if len(line) < 2 || line[len(line)-2] != '\r' || line[len(line)-1] != '\n' {
		return errors.New("proxyproto v1: missing CRLF or header too long")
	}
	s := string(line[:len(line)-2])
	fields := strings.Split(s, " ")
	if len(fields) < 2 || fields[0] != "PROXY" {
		return errors.New("proxyproto v1: malformed header")
	}
	if fields[1] == "UNKNOWN" {
		return nil
	}
	if (fields[1] != "TCP4" && fields[1] != "TCP6") || len(fields) != 6 {
		return fmt.Errorf("proxyproto v1: invalid fields %q", s)
	}
	srcIP := net.ParseIP(fields[2])
	dstIP := net.ParseIP(fields[3])
	srcPort, err1 := strconv.Atoi(fields[4])
	dstPort, err2 := strconv.Atoi(fields[5])
	if srcIP == nil || dstIP == nil || err1 != nil || err2 != nil || srcPort < 0 || srcPort > 65535 || dstPort < 0 || dstPort > 65535 {
		return fmt.Errorf("proxyproto v1: invalid address/port in %q", s)
	}
	c.remoteAddr = &net.TCPAddr{IP: srcIP, Port: srcPort}
	c.localAddr = &net.TCPAddr{IP: dstIP, Port: dstPort}
	return nil
}

func (c *proxyProtoConn) Read(p []byte) (int, error) {
	if err := c.ensureParsed(); err != nil {
		return 0, err
	}
	return c.br.Read(p)
}

func (c *proxyProtoConn) RemoteAddr() net.Addr {
	_ = c.ensureParsed()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remoteAddr
}

func (c *proxyProtoConn) LocalAddr() net.Addr {
	_ = c.ensureParsed()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.localAddr
}

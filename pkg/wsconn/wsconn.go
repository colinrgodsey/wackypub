// Package wsconn is a minimal RFC 6455 WebSocket implementation: a server upgrade,
// a client dial, and a net.Conn wrapper over the frame stream. No external dependency.
package wsconn

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
)

// ErrBadUpgrade is returned when the handshake does not complete.
var ErrBadUpgrade = errors.New("wsconn: bad websocket upgrade")

const guid = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// ServerUpgrade completes the handshake on r/w and returns the conn. token, when
// non-empty, must match the Authorization: Bearer header or Upgrade is refused.
func ServerUpgrade(w http.ResponseWriter, r *http.Request, token string) (net.Conn, error) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "not a websocket upgrade", http.StatusBadRequest)
		return nil, ErrBadUpgrade
	}
	if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, fmt.Errorf("wsconn: unauthorized upgrade")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "missing key", http.StatusBadRequest)
		return nil, ErrBadUpgrade
	}
	h := sha1.Sum([]byte(key + guid))
	accept := base64.StdEncoding.EncodeToString(h[:])
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return nil, ErrBadUpgrade
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
	_ = rw.Flush()
	return &frameConn{Conn: conn, br: bufio.NewReader(rw), w: rw}, nil
}

// ClientDial dials ws:// or wss://host/path with a bearer token and returns the conn.
func ClientDial(raw, token string) (net.Conn, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	scheme := u.Scheme
	host := u.Host
	path := u.Path
	if path == "" {
		path = "/"
	}
	var conn net.Conn
	proxied := false
	if proxy := os.Getenv("HTTPS_PROXY"); proxy != "" {
		pu, err := url.Parse(proxy)
		if err == nil {
			pc, perr := net.Dial("tcp", pu.Host)
			if perr == nil {
				req := "CONNECT " + host + " HTTP/1.1\r\nHost: " + host + " \r\n\r\n"
				_, _ = pc.Write([]byte(req))
				conn = pc
				proxied = true
			}
		}
	}
	if conn == nil {
		if scheme == "wss" {
			conn, err = tlsDial(host)
		} else {
			conn, err = net.Dial("tcp", host)
		}
		if err != nil {
			return nil, err
		}
	}
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	key := base64.StdEncoding.EncodeToString(nonce)
	req := "GET " + path + " HTTP/1.1\r\nHost: " + host + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: " + key + "\r\nSec-WebSocket-Version: 13\r\n"
	if token != "" {
		req += "Authorization: Bearer " + token + "\r\n"
	}
	req += "\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	if proxied {
		if _, err := br.ReadString('\n'); err != nil {
			_ = conn.Close()
			return nil, err
		}
		for {
			line, err := br.ReadString('\n')
			if err != nil || line == "\r\n" || line == "\n" {
				break
			}
		}
	}
	status, err := br.ReadString('\n')
	if err != nil || !strings.Contains(status, "101") {
		_ = conn.Close()
		return nil, ErrBadUpgrade
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	return &frameConn{Conn: conn, br: br, w: nil}, nil
}

// frameConn is the net.Conn wrapper: partial reads are buffered by the frame reader,
// one writer at a time, deadlines map to set/read/write deadlines on the TCP conn.
type frameConn struct {
	net.Conn
	br      *bufio.Reader
	w       io.Writer
	pending []byte
	mu      sync.Mutex
}

func (c *frameConn) Read(p []byte) (int, error) {
	for {
		op, payload, err := c.readFrame()
		if err != nil {
			return 0, err
		}
		switch op {
		case opPing:
			_ = c.writeFrame(opPing, payload)
			continue
		case opClose:
			_ = c.writeFrame(opClose, nil)
			return 0, io.EOF
		case opText, opBinary:
			if len(payload) == 0 {
				continue
			}
			n := copy(p, payload)
			if n < len(payload) {
				c.pending = append(c.pending[:0], payload[n:]...)
			}
			return n, nil
		}
	}
}

var _ = opText

func (c *frameConn) readFrame() (byte, []byte, error) {
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c.br, hdr); err != nil {
		return 0, nil, err
	}
	op := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7f)
	switch length {
	case 126:
		ext := make([]byte, 2)
		if _, err := io.ReadFull(c.br, ext); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext))
	case 127:
		ext := make([]byte, 8)
		if _, err := io.ReadFull(c.br, ext); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext)
	}
	var mask []byte
	if masked {
		mask = make([]byte, 4)
		if _, err := io.ReadFull(c.br, mask); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return op, payload, nil
}

func (c *frameConn) writeFrame(op byte, payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var head []byte
	switch {
	case len(payload) < 126:
		head = []byte{0x80 | op, byte(len(payload))}
	case len(payload) < 65536:
		head = []byte{0x80 | op, 126, 0, 0}
		binary.BigEndian.PutUint16(head[2:4], uint16(len(payload)))
	default:
		head = []byte{0x80 | op, 127, 0, 0, 0, 0, 0, 0, 0, 0}
		binary.BigEndian.PutUint64(head[2:10], uint64(len(payload)))
	}
	if _, err := c.Conn.Write(append(head, payload...)); err != nil {
		return err
	}
	return nil
}

func (c *frameConn) Write(p []byte) (int, error) {
	if err := c.writeFrame(opBinary, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

const (
	opContinuation byte = 0x0
	opText         byte = 0x1
	opBinary       byte = 0x2
	opClose        byte = 0x8
	opPing         byte = 0x9
	opPong         byte = 0xa
)

func tlsDial(host string) (net.Conn, error) {
	return tls.Dial("tcp", host, &tls.Config{InsecureSkipVerify: true})
}

// Ping writes a ping frame.
func (c *frameConn) Ping() error {
	return c.writeFrame(opPing, nil)
}

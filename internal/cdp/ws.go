package cdp

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

// ValidateLoopbackWSURL verifies that raw is a valid loopback ws(s) URL.
func ValidateLoopbackWSURL(raw string) error {
	return netguard.ValidateLoopbackWSURL(raw)
}

// Minimal RFC 6455 client WebSocket over stdlib net.Dial (zero external deps).
type wsConn struct {
	conn       net.Conn
	br         *bufio.Reader
	writeMu    sync.Mutex
	serverMode bool
}

func dialWS(ctx context.Context, wsURL string) (*wsConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidateLoopbackWSURL(wsURL); err != nil {
		return nil, err
	}
	u, err := url.Parse(wsURL)
	if err != nil {
		return nil, err
	}
	host := u.Host
	if u.Port() == "" {
		port := "80"
		if u.Scheme == "wss" {
			port = "443"
		}
		host = net.JoinHostPort(u.Hostname(), port)
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	// Abort the handshake promptly when the caller is cancelled or the turn is
	// disconnected, and bound it by any context deadline.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket key generation failed: %w", err)
	}
	key := base64.StdEncoding.EncodeToString(keyBytes[:])
	path := u.RequestURI()
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", path, u.Host, key)
	if _, err := io.WriteString(conn, req); err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("websocket handshake failed: %w", err)
	}
	statusFields := strings.Fields(status)
	if len(statusFields) < 2 || statusFields[1] != "101" {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket handshake failed: %s", strings.TrimSpace(status))
	}
	wantSum := sha1.Sum([]byte(key + wsGUID))
	wantAccept := base64.StdEncoding.EncodeToString(wantSum[:])
	var gotAccept string
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			break
		}
		if k, v, ok := strings.Cut(trimmed, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Sec-WebSocket-Accept") {
			gotAccept = strings.TrimSpace(v)
		}
	}
	if gotAccept != wantAccept {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket handshake failed: invalid Sec-WebSocket-Accept")
	}
	stop()
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return &wsConn{conn: conn, br: br}, nil
}

func (w *wsConn) close() { _ = w.conn.Close() }

func (w *wsConn) writeFrame(finOpcode byte, payload []byte) error {
	n := len(payload)
	frame := make([]byte, 0, 14+n)
	frame = append(frame, finOpcode)
	maskBit := byte(0x80)
	if w.serverMode {
		maskBit = 0
	}
	switch {
	case n < 126:
		frame = append(frame, maskBit|byte(n))
	case n < 65536:
		frame = append(frame, maskBit|126, byte(n>>8), byte(n))
	default:
		frame = append(frame, maskBit|127)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(n))
		frame = append(frame, b[:]...)
	}
	if w.serverMode {
		frame = append(frame, payload...)
	} else {
		var mask [4]byte
		if _, err := rand.Read(mask[:]); err != nil {
			return fmt.Errorf("websocket mask generation failed: %w", err)
		}
		frame = append(frame, mask[:]...)
		for i := 0; i < n; i++ {
			frame = append(frame, payload[i]^mask[i%4])
		}
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	_ = w.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := w.conn.Write(frame)
	return err
}

func (w *wsConn) writeText(payload []byte) error {
	return w.writeFrame(0x81, payload) // FIN + text frame
}

func (w *wsConn) writePong(payload []byte) error {
	return w.writeFrame(0x8A, payload) // FIN + pong frame
}

const (
	maxWSMessageBytes  = 32 << 20 // 32 MiB max reassembled WebSocket message
	maxWSControlBytes  = 125      // RFC 6455 §5.5 control frame payload limit
	maxWSMessageFrames = 16384    // bound continuation frame count
)

func (w *wsConn) readText() ([]byte, error) {
	var full []byte
	frames := 0
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(w.br, hdr[:]); err != nil {
			return nil, err
		}
		if hdr[0]&0x70 != 0 {
			return nil, errors.New("invalid websocket frame: reserved bits set")
		}
		fin := hdr[0]&0x80 != 0
		opcode := hdr[0] & 0x0F
		switch opcode {
		case 0x0, 0x1, 0x2, 0x8, 0x9, 0xA:
		default:
			return nil, fmt.Errorf("invalid websocket opcode: 0x%x", opcode)
		}
		masked := hdr[1]&0x80 != 0
		length := uint64(hdr[1] & 0x7F)
		if length == 126 {
			var ext [2]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		} else if length == 127 {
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
		isControl := opcode&0x08 != 0
		if isControl {
			if !fin || length > maxWSControlBytes {
				return nil, errors.New("invalid websocket control frame")
			}
		} else {
			frames++
			if frames > maxWSMessageFrames {
				return nil, errors.New("websocket message too many frames")
			}
			if length > maxWSMessageBytes || uint64(len(full)) > maxWSMessageBytes-length {
				return nil, errors.New("websocket message too large")
			}
		}
		buf := make([]byte, length)
		if _, err := io.ReadFull(w.br, buf); err != nil {
			return nil, err
		}
		if masked {
			for i := range buf {
				buf[i] ^= mask[i%4]
			}
		}
		if opcode == 0x8 {
			return nil, io.EOF
		}
		if opcode == 0x9 {
			if err := w.writePong(buf); err != nil {
				return nil, fmt.Errorf("websocket pong failed: %w", err)
			}
			continue
		}
		if opcode == 0xA {
			continue
		}
		full = append(full, buf...)
		if fin {
			return full, nil
		}
	}
}

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// acceptWS upgrades an incoming HTTP/1.1 request to an RFC 6455 server WebSocket.
func acceptWS(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		!strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") {
		http.Error(w, "Expected WebSocket upgrade", http.StatusUpgradeRequired)
		return nil, errors.New("missing websocket upgrade headers")
	}
	if ver := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")); ver != "13" {
		w.Header().Set("Sec-WebSocket-Version", "13")
		http.Error(w, "Unsupported WebSocket version", http.StatusUpgradeRequired)
		return nil, errors.New("unsupported Sec-WebSocket-Version")
	}
	secKey := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if secKey == "" {
		http.Error(w, "Missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("missing Sec-WebSocket-Key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "WebSocket hijacking unsupported", http.StatusInternalServerError)
		return nil, errors.New("response writer does not support hijacking")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	sum := sha1.Sum([]byte(secKey + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	resp := fmt.Sprintf("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetWriteDeadline(time.Time{})
	return &wsConn{conn: conn, br: rw.Reader, serverMode: true}, nil
}

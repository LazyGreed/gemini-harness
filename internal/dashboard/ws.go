package dashboard

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// handleUIWebSocket upgrades a loopback, same-origin Control Center connection
// to a zero-dependency RFC 6455 WebSocket multiplexing lightweight status snapshots
// and pure-link ping/pong RTT heartbeats.
func (d *Dashboard) handleUIWebSocket(w http.ResponseWriter, r *http.Request, sameOrigin bool) {
	if !sameOrigin {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		!strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") {
		http.Error(w, "WebSocket upgrade required", http.StatusUpgradeRequired)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "Missing Sec-WebSocket-Key", http.StatusBadRequest)
		return
	}
	if d.sseClients.Add(1) > maxSSEClients {
		d.sseClients.Add(-1)
		http.Error(w, "Too many live clients", http.StatusTooManyRequests)
		return
	}
	defer d.sseClients.Add(-1)

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "WebSocket hijacking unsupported", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		return
	}
	if err := rw.Flush(); err != nil {
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	var writeMu sync.Mutex

	// Reader goroutine handles client ping/pong and close frames with read deadline.
	const wsReadTimeout = 60 * time.Second
	incoming := make(chan string, 4)
	go func() {
		defer close(incoming)
		for {
			_ = conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
			op, payload, err := readWSFrame(rw.Reader)
			if err != nil {
				cancel()
				return
			}
			switch op {
			case 0x8: // close
				cancel()
				return
			case 0x9: // ping -> pong
				_ = writeWSFrame(&writeMu, conn, 0xA, payload)
			case 0xA: // pong refreshes read deadline
			case 0x1: // text (e.g. {"type":"ping"})
				select {
				case incoming <- string(payload):
				default:
				}
			}
		}
	}()

	pushState := func() error {
		var payload any
		if d.actions != nil && d.actions.LightState != nil {
			payload = map[string]any{"type": "state", "data": d.actions.LightState()}
		} else {
			payload = map[string]any{"type": "state", "data": map[string]any{"stopped": d.controller != nil && d.controller.IsStopped()}}
		}
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		return writeWSFrame(&writeMu, conn, 0x1, b)
	}

	if err := pushState(); err != nil {
		return
	}

	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-incoming:
			if !ok {
				return
			}
			if strings.Contains(msg, `"ping"`) {
				pong, _ := json.Marshal(map[string]any{"type": "pong", "ts_ms": time.Now().UnixMilli()})
				if err := writeWSFrame(&writeMu, conn, 0x1, pong); err != nil {
					return
				}
			}
		case <-ticker.C:
			if err := writeWSFrame(&writeMu, conn, 0x9, nil); err != nil {
				return
			}
			if err := pushState(); err != nil {
				return
			}
		}
	}
}

func readWSFrame(r *bufio.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > 64<<10 {
		return 0, nil, errors.New("ws frame too large")
	}
	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(r, maskKey[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= maskKey[i%4]
		}
	}
	return opcode, payload, nil
}

func writeWSFrame(mu *sync.Mutex, conn net.Conn, opcode byte, payload []byte) error {
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	n := len(payload)
	var hlen int
	switch {
	case n < 126:
		hlen = 2
	case n <= 65535:
		hlen = 4
	default:
		hlen = 10
	}
	frame := make([]byte, hlen+n)
	frame[0] = 0x80 | (opcode & 0x0F)
	switch {
	case n < 126:
		frame[1] = byte(n)
	case n <= 65535:
		frame[1] = 126
		binary.BigEndian.PutUint16(frame[2:4], uint16(n))
	default:
		frame[1] = 127
		binary.BigEndian.PutUint64(frame[2:10], uint64(n))
	}
	copy(frame[hlen:], payload)
	_, err := conn.Write(frame)
	return err
}

// ServeRangePreview streams an io.ReadSeeker with HTTP 206 Range support for
// bounded artifact and log inspection in the Control Center.
func ServeRangePreview(w http.ResponseWriter, r *http.Request, name string, modTime time.Time, content io.ReadSeeker) {
	w.Header().Set("Accept-Ranges", "bytes")
	http.ServeContent(w, r, name, modTime, content)
}

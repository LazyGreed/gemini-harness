package ops

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

const invalidTunnelSecret = "Unauthorized: Invalid tunnel secret"

const (
	tunnelRegistered    = "Registered tunnel connection"
	tunnelRegisterError = "Register tunnel error from server side"
)

var consoleRegistrationFields = regexp.MustCompile(`^connIndex=[0-9]{1,3} connection=[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}( |$)`)

// tunnelLog recognizes cloudflared stderr frames and queues only fixed operator messages.
type tunnelLog struct {
	notices     chan<- string
	line        [16 * 1024]byte
	length      int
	discardLine bool
	connected   bool
	rejected    bool
}

func (log *tunnelLog) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		part, rest, complete := bytes.Cut(p, []byte{'\n'})
		if !log.discardLine {
			if len(part) > len(log.line)-log.length || bytes.IndexByte(part, 0) >= 0 {
				log.discardLine = true
			} else {
				log.length += copy(log.line[log.length:], part)
			}
		}
		if complete {
			if !log.discardLine {
				log.report(log.line[:log.length])
			}
			log.length = 0
			log.discardLine = false
		}
		p = rest
	}
	return n, nil
}

func (log *tunnelLog) report(line []byte) {
	if len(line) == 0 || (log.connected && log.rejected) {
		return
	}
	var event string
	if line[0] == '{' {
		event = tunnelJSONEvent(line)
	} else {
		event = tunnelConsoleEvent(string(line))
	}
	switch event {
	case tunnelRegistered:
		if !log.connected {
			log.connected = true
			log.notice("Cloudflare tunnel connected")
		}
	case tunnelRegisterError:
		if !log.rejected {
			log.rejected = true
			log.notice("Cloudflare rejected the tunnel secret. Use credentials for the configured tunnel in .harness/private/cloudflared-config.yml, then restart.")
		}
	}
}

func tunnelConsoleEvent(line string) string {
	timestamp, frame, _ := strings.Cut(line, " ")
	if _, err := time.Parse(time.RFC3339, timestamp); err != nil {
		return ""
	}
	// Zerolog orders the registration fields by name and puts error first when present.
	if fields, ok := strings.CutPrefix(frame, "INF "+tunnelRegistered+" "); ok && consoleRegistrationFields.MatchString(fields) {
		return tunnelRegistered
	}
	const rejected = "ERR " + tunnelRegisterError + " error=\"" + invalidTunnelSecret + "\""
	if rest, ok := strings.CutPrefix(frame, rejected); ok && (rest == "" || rest[0] == ' ') {
		return tunnelRegisterError
	}
	return ""
}

func tunnelJSONEvent(line []byte) string {
	var event struct {
		Time       string `json:"time"`
		Level      string `json:"level"`
		Message    string `json:"message"`
		Error      string `json:"error"`
		ConnIndex  *uint8 `json:"connIndex"`
		Connection string `json:"connection"`
	}
	if err := json.Unmarshal(line, &event); err != nil {
		return ""
	}
	if _, err := time.Parse(time.RFC3339, event.Time); err != nil {
		return ""
	}
	if event.Level == "info" && event.Message == tunnelRegistered && event.ConnIndex != nil && event.Connection != "" {
		return tunnelRegistered
	}
	if event.Level == "error" && event.Message == tunnelRegisterError && event.Error == invalidTunnelSecret {
		return tunnelRegisterError
	}
	return ""
}

func (log *tunnelLog) notice(message string) {
	select {
	case log.notices <- message:
	default:
	}
}

func startTunnelNotices(out io.Writer) (chan<- string, func()) {
	// Each launch has at most one connecting, registered, and rejected notice.
	notices := make(chan string, 3)
	done := make(chan struct{})
	stop := make(chan struct{})
	go func() {
		defer close(done)
		if out == nil {
			return
		}
		for message := range notices {
			select {
			case <-stop:
				return
			default:
				fmt.Fprintln(out, message)
			}
		}
	}()
	return notices, func() {
		close(notices)
		// Give normal sinks time to flush notices from a child that exited immediately.
		timer := time.NewTimer(100 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			close(stop)
		}
	}
}

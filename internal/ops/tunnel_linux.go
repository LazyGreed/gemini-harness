package ops

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// tunnelLog reads the cloudflared JSON logfile stream and emits only fixed operator messages.
type tunnelLog struct {
	out         io.Writer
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
	if len(line) == 0 || line[0] != '{' {
		return
	}
	var event struct {
		Level      string `json:"level"`
		Message    string `json:"message"`
		Error      string `json:"error"`
		ConnIndex  *uint8 `json:"connIndex"`
		Connection string `json:"connection"`
	}
	if err := json.Unmarshal(line, &event); err != nil {
		return
	}
	switch event.Message {
	case "Registered tunnel connection":
		if !log.connected && event.Level == "info" && event.ConnIndex != nil && event.Connection != "" {
			log.connected = true
			log.print("Cloudflare tunnel connected")
		}
	case "Register tunnel error from server side":
		if !log.rejected && event.Level == "error" && event.Error == "Unauthorized: Invalid tunnel secret" {
			log.rejected = true
			log.print("Cloudflare rejected the tunnel secret. Use credentials for the configured tunnel in .harness/private/cloudflared-config.yml, then restart.")
		}
	}
}

func (log *tunnelLog) print(message string) {
	if log.out != nil {
		fmt.Fprintln(log.out, message)
	}
}

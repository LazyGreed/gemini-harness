package devtools

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/netguard"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

// MonitorOptions configures bounded condition waiting.
type MonitorOptions struct {
	Kind       string
	Target     string
	Pattern    string
	StatusCode int
	Invert     bool
	FromStart  bool
	OnChange   bool
	TimeoutSec int
	IntervalMs int
	HostMode   bool
	OnReady    func() // optional hook invoked after initial state capture, before polling
	JobID      string
	SessionID  string
	ReadJobLog func(ctx context.Context, jobID string) (string, error)
	ReadPTY    func(ctx context.Context, sessionID string) (string, error)
	Progress   func(msg string) // optional progress heartbeat callback
	Ephemeral  bool             // mark returned results as ephemeral watch polls
}

// MonitorResult reports the outcome of a monitor wait.
type MonitorResult struct {
	OK         bool    `json:"ok"`
	Matched    bool    `json:"matched"`
	TimedOut   bool    `json:"timed_out"`
	Kind       string  `json:"kind"`
	Target     string  `json:"target"`
	ElapsedSec float64 `json:"elapsed_sec"`
	Checks     int     `json:"checks"`
	Match      string  `json:"match,omitempty"`
	StatusCode int     `json:"status_code,omitempty"`
	Detail     string  `json:"detail,omitempty"`
	Ephemeral  bool    `json:"ephemeral,omitempty"`
}

// Monitor polls a target until a condition is met or timeout expires.
func Monitor(ctx context.Context, workspaceRoot string, opts MonitorOptions) (MonitorResult, error) {
	kind := strings.ToLower(strings.TrimSpace(opts.Kind))
	target := strings.TrimSpace(opts.Target)
	jobID := strings.TrimSpace(opts.JobID)
	sessionID := strings.TrimSpace(opts.SessionID)

	if kind == "" {
		switch {
		case jobID != "":
			kind = "job"
		case sessionID != "":
			kind = "pty"
		}
	}

	var re *regexp.Regexp
	if strings.TrimSpace(opts.Pattern) != "" {
		compiled, err := regexp.Compile(opts.Pattern)
		if err != nil {
			return MonitorResult{}, fmt.Errorf("monitor: invalid pattern regex: %w", err)
		}
		re = compiled
	}

	timeoutSec := opts.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 20
	}
	if timeoutSec > 120 {
		timeoutSec = 120
	}
	intervalMs := opts.IntervalMs
	if intervalMs <= 0 {
		intervalMs = 250
	}
	if intervalMs < 50 {
		intervalMs = 50
	}
	if intervalMs > 5000 {
		intervalMs = 5000
	}

	// Validate kind-specific inputs up front before entering the poll loop.
	var (
		httpURL      string
		pid          int
		initMod      time.Time
		initSize     int64
		initExists   bool
		logOffset    int64
		streamID     string
		streamRead   func(context.Context, string) (string, error)
		streamOffset int
	)

	switch {
	case kind == "job" || (kind == "log" && jobID != ""):
		if re == nil {
			return MonitorResult{}, errors.New("monitor: pattern is required for job kind")
		}
		if opts.ReadJobLog == nil {
			return MonitorResult{}, errors.New("monitor: ReadJobLog callback is required for job monitoring")
		}
		streamID = jobID
		if streamID == "" {
			streamID = target
		}
		if streamID == "" {
			return MonitorResult{}, errors.New("monitor: job_id or target is required for job kind")
		}
		target = streamID
		streamRead = opts.ReadJobLog
		if !opts.FromStart {
			if content, err := streamRead(ctx, streamID); err == nil {
				streamOffset = len(content)
			}
		}
	case kind == "pty" || (kind == "log" && sessionID != ""):
		if re == nil {
			return MonitorResult{}, errors.New("monitor: pattern is required for pty kind")
		}
		if opts.ReadPTY == nil {
			return MonitorResult{}, errors.New("monitor: ReadPTY callback is required for pty monitoring")
		}
		streamID = sessionID
		if streamID == "" {
			streamID = target
		}
		if streamID == "" {
			return MonitorResult{}, errors.New("monitor: session_id or target is required for pty kind")
		}
		target = streamID
		streamRead = opts.ReadPTY
		if !opts.FromStart {
			if content, err := streamRead(ctx, streamID); err == nil {
				streamOffset = len(content)
			}
		}
	default:
		if target == "" {
			return MonitorResult{}, errors.New("monitor: target is required")
		}
		switch kind {
		case "http":
			u, err := url.Parse(target)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
				return MonitorResult{}, errors.New("monitor: http target must be a valid http(s) URL")
			}
			if err := netguard.ValidateFetchHost(ctx, u.Hostname()); err != nil {
				return MonitorResult{}, err
			}
			httpURL = u.String()
		case "tcp":
			host, port, err := net.SplitHostPort(target)
			if err != nil || strings.TrimSpace(host) == "" || strings.TrimSpace(port) == "" {
				return MonitorResult{}, errors.New("monitor: tcp target must be host:port")
			}
			if err := netguard.ValidateFetchHost(ctx, host); err != nil {
				return MonitorResult{}, err
			}
		case "file":
			if _, err := hostpath.Resolve(workspaceRoot, target, opts.HostMode); err != nil {
				return MonitorResult{}, err
			}
			if f, info, err := openMonitorFileNoFollow(workspaceRoot, target, opts.HostMode); err == nil {
				_ = f.Close()
				initExists = true
				initMod = info.ModTime()
				initSize = info.Size()
			}
		case "log":
			if re == nil {
				return MonitorResult{}, errors.New("monitor: pattern is required for log kind")
			}
			if _, err := hostpath.Resolve(workspaceRoot, target, opts.HostMode); err != nil {
				return MonitorResult{}, err
			}
			if !opts.FromStart {
				if f, info, err := openMonitorFileNoFollow(workspaceRoot, target, opts.HostMode); err == nil {
					_ = f.Close()
					logOffset = info.Size()
				}
			}
		case "pid":
			n, err := strconv.Atoi(target)
			if err != nil || n <= 0 {
				return MonitorResult{}, errors.New("monitor: pid target must be a positive integer")
			}
			pid = n
		default:
			return MonitorResult{}, fmt.Errorf("monitor: unsupported kind %q (valid: http, tcp, file, log, pid, job, pty)", kind)
		}
	}

	httpTransport := netguard.NewSafeHTTPTransport(3 * time.Second)
	defer httpTransport.CloseIdleConnections()

	httpClient := &http.Client{
		Timeout:   3 * time.Second,
		Transport: httpTransport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("monitor: disallowed redirect scheme %q", req.URL.Scheme)
			}
			return netguard.ValidateFetchHost(req.Context(), req.URL.Hostname())
		},
	}

	progressCtx := ctx
	if opts.Progress != nil {
		parentHas := gateway.HasProgressReporter(ctx)
		progressCtx = gateway.WithProgressReporter(ctx, func(u gateway.ProgressUpdate) {
			opts.Progress(u.Message)
			if parentHas {
				gateway.ReportProgress(ctx, u)
			}
		})
	}
	stopProgress := gateway.StartProgressHeartbeat(progressCtx, 0, fmt.Sprintf("monitor (%s %s)", kind, target))
	defer stopProgress("")

	if opts.OnReady != nil {
		opts.OnReady()
	}

	start := time.Now()
	deadline := start.Add(time.Duration(timeoutSec) * time.Second)
	ticker := time.NewTicker(time.Duration(intervalMs) * time.Millisecond)
	defer ticker.Stop()

	checks := 0
	var lastDetail string
	var lastStatus int

	for {
		checks++
		var matched bool
		var matchText string

		if streamRead != nil {
			content, err := streamRead(ctx, streamID)
			if err != nil {
				lastDetail = err.Error()
			} else {
				if len(content) < streamOffset {
					streamOffset = 0
				}
				chunk := content[streamOffset:]
				for _, line := range strings.Split(chunk, "\n") {
					if re.MatchString(line) {
						matched = true
						matchText = safefs.TrimAndTruncateUTF8(line, 400)
						break
					}
				}
				if matched {
					streamOffset = len(content)
				} else if lastNL := strings.LastIndexByte(chunk, '\n'); lastNL >= 0 {
					streamOffset += lastNL + 1
				}
				lastDetail = fmt.Sprintf("scanned up to byte %d", len(content))
			}
		} else {
			switch kind {
			case "http":
				reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, httpURL, nil)
				if err == nil {
					req.Header.Set("User-Agent", "gemini-harness-monitor")
					resp, reqErr := httpClient.Do(req)
					if reqErr != nil {
						lastStatus = 0
						lastDetail = reqErr.Error()
						matched = opts.Invert
					} else {
						bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 128<<10))
						resp.Body.Close()
						lastStatus = resp.StatusCode
						statusOK := (opts.StatusCode > 0 && resp.StatusCode == opts.StatusCode) ||
							(opts.StatusCode == 0 && resp.StatusCode >= 200 && resp.StatusCode < 300)
						patOK := true
						if re != nil {
							loc := re.FindString(string(bodyBytes))
							patOK = loc != ""
							if patOK {
								matchText = safefs.TrimAndTruncateUTF8(loc, 400)
							}
						}
						cond := statusOK && patOK
						if opts.Invert {
							matched = !cond
						} else {
							matched = cond
						}
						lastDetail = fmt.Sprintf("HTTP %d", resp.StatusCode)
					}
				} else {
					lastDetail = err.Error()
				}
				cancel()

			case "tcp":
				d := netguard.NewSafeDialer(1 * time.Second)
				conn, err := d.DialContext(ctx, "tcp", target)
				if err == nil {
					_ = conn.Close()
					lastDetail = "connected"
					matched = !opts.Invert
				} else {
					lastDetail = err.Error()
					matched = opts.Invert
				}

			case "file":
				f, info, err := openMonitorFileNoFollow(workspaceRoot, target, opts.HostMode)
				if err != nil {
					lastDetail = err.Error()
					if opts.Invert {
						matched = os.IsNotExist(err)
					}
				} else {
					lastDetail = fmt.Sprintf("exists (%d bytes)", info.Size())
					cond := true
					if opts.OnChange {
						cond = !initExists || !info.ModTime().Equal(initMod) || info.Size() != initSize
					}
					if cond && re != nil {
						if !info.Mode().IsRegular() {
							cond = false
							lastDetail = "target is not a regular file"
						} else {
							data, readErr := io.ReadAll(io.LimitReader(f, 512<<10))
							if readErr != nil {
								cond = false
								lastDetail = readErr.Error()
							} else {
								loc := re.FindString(string(data))
								cond = loc != ""
								if cond {
									matchText = safefs.TrimAndTruncateUTF8(loc, 400)
								}
							}
						}
					}
					_ = f.Close()
					if opts.Invert {
						matched = !cond
					} else {
						matched = cond
					}
				}

			case "log":
				f, info, err := openMonitorFileNoFollow(workspaceRoot, target, opts.HostMode)
				if err != nil {
					lastDetail = err.Error()
				} else {
					if !info.Mode().IsRegular() {
						lastDetail = "target is not a regular file"
					} else {
						if info.Size() < logOffset {
							logOffset = 0 // file was truncated or rotated
						}
						if _, seekErr := f.Seek(logOffset, io.SeekStart); seekErr == nil {
							scanner := bufio.NewScanner(io.LimitReader(f, 1<<20))
							scanner.Buffer(make([]byte, 0, 64<<10), 256<<10)
							for scanner.Scan() {
								line := scanner.Text()
								if re.MatchString(line) {
									matched = true
									matchText = safefs.TrimAndTruncateUTF8(line, 400)
									break
								}
							}
							if cur, posErr := f.Seek(0, io.SeekCurrent); posErr == nil {
								logOffset = cur
							}
							lastDetail = fmt.Sprintf("scanned up to byte %d", logOffset)
						}
					}
					_ = f.Close()
				}

			case "pid":
				alive := processAlive(pid)
				if alive {
					lastDetail = fmt.Sprintf("pid %d running", pid)
				} else {
					lastDetail = fmt.Sprintf("pid %d exited", pid)
				}
				// Default for pid: wait until process exits (!alive). Invert: wait until alive.
				if opts.Invert {
					matched = alive
				} else {
					matched = !alive
				}
			}
		}

		if matched {
			stopProgress(fmt.Sprintf("matched after %d checks", checks))
			return MonitorResult{
				OK:         true,
				Matched:    true,
				TimedOut:   false,
				Kind:       kind,
				Target:     target,
				ElapsedSec: roundSec(time.Since(start)),
				Checks:     checks,
				Match:      matchText,
				StatusCode: lastStatus,
				Detail:     lastDetail,
				Ephemeral:  opts.Ephemeral,
			}, nil
		}

		if time.Now().After(deadline) {
			stopProgress(fmt.Sprintf("timed out after %d checks", checks))
			return MonitorResult{
				OK:         false,
				Matched:    false,
				TimedOut:   true,
				Kind:       kind,
				Target:     target,
				ElapsedSec: roundSec(time.Since(start)),
				Checks:     checks,
				StatusCode: lastStatus,
				Detail:     lastDetail,
				Ephemeral:  opts.Ephemeral,
			}, nil
		}

		select {
		case <-ctx.Done():
			return MonitorResult{Ephemeral: opts.Ephemeral}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// openMonitorFileNoFollow re-validates confinement on every poll iteration and
// opens the target without following symlinks (component-by-component from
// workspaceRoot when hostMode is false, or O_NOFOLLOW from parent dir in hostMode).
func openMonitorFileNoFollow(workspaceRoot, target string, hostMode bool) (*os.File, os.FileInfo, error) {
	p, err := hostpath.Resolve(workspaceRoot, target, hostMode)
	if err != nil {
		return nil, nil, err
	}
	if !hostMode {
		root := workspaceRoot
		if realRoot, err := filepath.EvalSymlinks(workspaceRoot); err == nil {
			root = realRoot
		}
		rel, err := filepath.Rel(root, p)
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			return nil, nil, fmt.Errorf("%w: %q", safefs.ErrPathEscape, target)
		}
		rootDir, err := os.Open(root)
		if err != nil {
			return nil, nil, err
		}
		defer rootDir.Close()
		parentDir, err := safefs.OpenDirUnder(rootDir, filepath.Dir(rel), false, 0)
		if err != nil {
			return nil, nil, err
		}
		defer parentDir.Close()
		f, err := safefs.OpenAtNoFollow(parentDir, filepath.Base(rel), syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, nil, err
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		return f, info, nil
	}
	parentDir, err := os.Open(filepath.Dir(p))
	if err != nil {
		return nil, nil, err
	}
	defer parentDir.Close()
	f, err := safefs.OpenAtNoFollow(parentDir, filepath.Base(p), syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func roundSec(d time.Duration) float64 {
	return float64(int64(d/time.Millisecond)) / 1000.0
}

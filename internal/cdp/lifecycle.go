package cdp

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// SetIdleTimeout configures how long an idle managed headless Chromium may run
// without CDP calls before being automatically reaped. A non-positive duration
// disables idle reaping.
func (c *Client) SetIdleTimeout(d time.Duration) {
	c.launchMu.Lock()
	defer c.launchMu.Unlock()
	c.stopReaper()
	c.mu.Lock()
	c.idleTimeout = d
	hasManaged := c.managedCmd != nil
	c.mu.Unlock()
	if hasManaged && d > 0 {
		c.startReaper()
	}
}

// HasManagedBrowser reports whether the client currently owns a launched Chromium process.
func (c *Client) HasManagedBrowser() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.managedCmd != nil
}

func (c *Client) touch() {
	c.mu.Lock()
	c.lastUsed = time.Now()
	c.mu.Unlock()
}

func (c *Client) startReaper() {
	c.mu.Lock()
	if c.closed || c.reaperStop != nil || c.managedCmd == nil || c.idleTimeout <= 0 {
		c.mu.Unlock()
		return
	}
	timeout := c.idleTimeout
	stop := make(chan struct{})
	done := make(chan struct{})
	c.reaperStop = stop
	c.reaperDone = done
	c.reaperWG.Add(1)
	c.mu.Unlock()

	interval := timeout / 2
	if interval > 30*time.Second {
		interval = 30 * time.Second
	}
	if interval < 5*time.Millisecond {
		interval = 5 * time.Millisecond
	}

	go func() {
		defer c.reaperWG.Done()
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				c.mu.Lock()
				if c.reaperStop != stop {
					c.mu.Unlock()
					return
				}
				if c.managedCmd == nil || c.idleTimeout <= 0 {
					c.reaperStop = nil
					c.reaperDone = nil
					c.mu.Unlock()
					return
				}
				if time.Since(c.lastUsed) < c.idleTimeout {
					c.mu.Unlock()
					continue
				}
				// Idle timeout reached: detach reaper & reap managed browser.
				c.reaperStop = nil
				c.reaperDone = nil
				sessions := c.sessions
				c.sessions = make(map[string]*targetSession)
				browserSess := c.browserSess
				c.browserSess = nil
				c.projectContexts = make(map[string]string)
				c.projectTargets = make(map[string]string)
				cmd := c.managedCmd
				dir := c.managedDir
				c.managedCmd = nil
				c.managedDir = ""
				c.mu.Unlock()

				for _, s := range sessions {
					s.close()
				}
				if browserSess != nil {
					browserSess.close()
				}
				stopManagedBrowser(cmd, dir)
				return
			}
		}
	}()
}

func (c *Client) stopReaper() {
	c.mu.Lock()
	stop := c.reaperStop
	done := c.reaperDone
	c.reaperStop = nil
	c.reaperDone = nil
	c.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
}

func (c *Client) closeInternal(markClosed bool) error {
	c.launchMu.Lock()
	defer c.launchMu.Unlock()
	return c.closeInternalLocked(markClosed)
}

func (c *Client) closeInternalLocked(markClosed bool) error {
	c.mu.Lock()
	if markClosed {
		c.closed = true
	}
	stop := c.reaperStop
	done := c.reaperDone
	c.reaperStop = nil
	c.reaperDone = nil
	sessions := c.sessions
	c.sessions = make(map[string]*targetSession)
	browserSess := c.browserSess
	c.browserSess = nil
	c.projectContexts = make(map[string]string)
	c.projectTargets = make(map[string]string)
	cmd := c.managedCmd
	dir := c.managedDir
	c.managedCmd = nil
	c.managedDir = ""
	c.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
	for _, s := range sessions {
		s.close()
	}
	if browserSess != nil {
		browserSess.close()
	}
	stopManagedBrowser(cmd, dir)
	c.closeBiDi()
	if markClosed && c.bridge != nil {
		c.bridge.Close()
	}
	c.reaperWG.Wait()
	return nil
}

func findChromiumBinary() (string, error) {
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable"} {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", errors.New("no Chrome/Chromium binary found in PATH (tried chromium, chromium-browser, google-chrome, google-chrome-stable)")
}

func stopManagedBrowser(cmd *exec.Cmd, dir string) {
	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		done := make(chan struct{})
		go func() {
			_, _ = cmd.Process.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
		}
	}
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func (c *Client) ensureConnected(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := c.listTargets(ctx, c.URL()); err == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := c.launchBrowser(ctx)
	return err
}

func (c *Client) launchBrowser(ctx context.Context) (any, error) {
	c.launchMu.Lock()
	defer c.launchMu.Unlock()
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return nil, ErrSessionClosed
	}
	if snap := c.Snapshot(ctx); snap.Connected {
		return map[string]any{
			"ok":              true,
			"launched":        false,
			"already_running": true,
			"url":             snap.URL,
			"browser":         snap.Browser,
			"targets":         snap.Targets,
		}, nil
	}
	bin, err := findChromiumBinary()
	if err != nil {
		return nil, err
	}
	base := c.URL()
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	port := u.Port()
	if port == "" {
		port = "9222"
	}
	userDataDir, err := os.MkdirTemp("", "gemini-cdp-*")
	if err != nil {
		return nil, fmt.Errorf("cdp: create profile dir: %w", err)
	}
	cmd := exec.Command(bin,
		"--headless=new",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port="+port,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-gpu",
		"--user-data-dir="+userDataDir,
		"about:blank",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(userDataDir)
		return nil, fmt.Errorf("cdp: launch %s: %w", bin, err)
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		stopManagedBrowser(cmd, userDataDir)
		return nil, ErrSessionClosed
	}
	oldCmd, oldDir := c.managedCmd, c.managedDir
	c.managedCmd = cmd
	c.managedDir = userDataDir
	c.lastUsed = time.Now()
	c.mu.Unlock()
	if oldCmd != nil || oldDir != "" {
		stopManagedBrowser(oldCmd, oldDir)
	}
	c.startReaper()

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			_ = c.closeInternalLocked(false)
			return nil, ctx.Err()
		}
		if snap := c.Snapshot(ctx); snap.Connected {
			return map[string]any{
				"ok":       true,
				"launched": true,
				"pid":      cmd.Process.Pid,
				"binary":   bin,
				"url":      snap.URL,
				"browser":  snap.Browser,
				"targets":  snap.Targets,
			}, nil
		}
		timer := time.NewTimer(150 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = c.closeInternalLocked(false)
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	_ = c.closeInternalLocked(false)
	return nil, fmt.Errorf("cdp: browser did not become ready on %s within 8s", base)
}

func (c *Client) closeBrowser() (any, error) {
	c.mu.Lock()
	hadManaged := c.managedCmd != nil
	c.mu.Unlock()
	_ = c.closeInternal(false)
	return map[string]any{"ok": true, "closed": true, "stopped_managed": hadManaged}, nil
}

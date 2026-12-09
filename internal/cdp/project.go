package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
)

func (c *Client) projectContextID(projectID string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.projectContexts[projectID]
}

func (c *Client) resolveTargetID(ctx context.Context, targetID, projectID string) (string, error) {
	if targetID != "" || projectID == "" {
		return targetID, nil
	}
	return c.ensureProjectTarget(ctx, projectID)
}

func (c *Client) ensureProjectTarget(ctx context.Context, projectID string) (string, error) {
	c.projectMu.Lock()
	defer c.projectMu.Unlock()

	if err := ctx.Err(); err != nil {
		return "", err
	}

	c.mu.RLock()
	existingTID := c.projectTargets[projectID]
	c.mu.RUnlock()

	targets, err := c.listTargets(ctx, c.URL())
	if err != nil {
		return "", err
	}
	if existingTID != "" {
		for _, t := range targets {
			if t.ID == existingTID {
				return existingTID, nil
			}
		}
		c.mu.Lock()
		delete(c.projectTargets, projectID)
		delete(c.projectContexts, projectID)
		c.mu.Unlock()
	}

	// Primary path: browser-level incognito BrowserContext + dedicated target.
	if ctxID, tid, err := c.createIsolatedProjectTarget(ctx); err == nil && tid != "" {
		c.mu.Lock()
		c.projectContexts[projectID] = ctxID
		c.projectTargets[projectID] = tid
		c.mu.Unlock()
		return tid, nil
	}

	// Fallback path 1: HTTP /json/new?about:blank for a dedicated target.
	if tid, err := c.createTargetHTTP(ctx, c.URL()); err == nil && tid != "" {
		c.mu.Lock()
		c.projectTargets[projectID] = tid
		c.mu.Unlock()
		return tid, nil
	}

	// Fallback path 2: pick an unassigned existing target (or targets[0]).
	if len(targets) == 0 {
		return "", errors.New("no inspectable Chrome page targets found")
	}
	c.mu.RLock()
	assigned := make(map[string]bool, len(c.projectTargets))
	for _, tid := range c.projectTargets {
		assigned[tid] = true
	}
	c.mu.RUnlock()
	chosen := targets[0].ID
	for _, t := range targets {
		if !assigned[t.ID] {
			chosen = t.ID
			break
		}
	}
	c.mu.Lock()
	c.projectTargets[projectID] = chosen
	c.mu.Unlock()
	return chosen, nil
}

func (c *Client) createIsolatedProjectTarget(ctx context.Context) (string, string, error) {
	ctxRes, err := c.callBrowser(ctx, "Target.createBrowserContext", nil)
	if err != nil {
		return "", "", err
	}
	ctxID, _ := ctxRes["browserContextId"].(string)
	if ctxID == "" {
		return "", "", errors.New("Target.createBrowserContext returned empty browserContextId")
	}
	tgtRes, err := c.callBrowser(ctx, "Target.createTarget", map[string]any{
		"url":              "about:blank",
		"browserContextId": ctxID,
	})
	if err != nil {
		_, _ = c.callBrowser(ctx, "Target.disposeBrowserContext", map[string]any{"browserContextId": ctxID})
		return "", "", err
	}
	tid, _ := tgtRes["targetId"].(string)
	if tid == "" {
		_, _ = c.callBrowser(ctx, "Target.disposeBrowserContext", map[string]any{"browserContextId": ctxID})
		return "", "", errors.New("Target.createTarget returned empty targetId")
	}
	return ctxID, tid, nil
}

func (c *Client) createTargetHTTP(ctx context.Context, base string) (string, error) {
	for _, method := range []string{http.MethodPut, http.MethodGet} {
		req, err := http.NewRequestWithContext(ctx, method, base+"/json/new?about:blank", nil)
		if err != nil {
			return "", err
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return "", err
		}
		var t Target
		decErr := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&t)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && decErr == nil && t.ID != "" {
			return t.ID, nil
		}
		if resp.StatusCode != http.StatusMethodNotAllowed {
			break
		}
	}
	return "", errors.New("cdp /json/new unavailable")
}

func (c *Client) browserSession(ctx context.Context) (*targetSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.RLock()
	existing := c.browserSess
	c.mu.RUnlock()
	if existing != nil && !existing.isClosed() {
		return existing, nil
	}
	ver, err := c.fetchVersion(ctx, c.URL())
	if err != nil {
		return nil, err
	}
	wsURL := strings.TrimSpace(ver["webSocketDebuggerUrl"])
	if wsURL == "" {
		return nil, errors.New("cdp /json/version did not expose webSocketDebuggerUrl")
	}
	ws, err := dialWS(ctx, wsURL)
	if err != nil {
		return nil, err
	}
	sess := newTargetSession(ws, func(closed *targetSession) {
		c.mu.Lock()
		if c.browserSess == closed {
			c.browserSess = nil
		}
		c.mu.Unlock()
	})
	c.mu.Lock()
	if prev := c.browserSess; prev != nil && !prev.isClosed() {
		c.mu.Unlock()
		sess.close()
		return prev, nil
	}
	c.browserSess = sess
	c.mu.Unlock()
	return sess, nil
}

func (c *Client) callBrowser(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sess, err := c.browserSession(ctx)
	if err != nil {
		return nil, err
	}
	res, err := sess.call(ctx, method, params)
	if err != nil && isRetryableSessionErr(ctx, err) {
		c.mu.Lock()
		if c.browserSess == sess {
			c.browserSess = nil
		}
		c.mu.Unlock()
		sess.close()
		sess, err = c.browserSession(ctx)
		if err != nil {
			return nil, err
		}
		res, err = sess.call(ctx, method, params)
	}
	return res, err
}

func (c *Client) closeProject(ctx context.Context, projectID string) (any, error) {
	c.projectMu.Lock()
	defer c.projectMu.Unlock()

	c.mu.Lock()
	ctxID := c.projectContexts[projectID]
	targetID := c.projectTargets[projectID]
	delete(c.projectContexts, projectID)
	delete(c.projectTargets, projectID)
	var sess *targetSession
	if targetID != "" {
		sess = c.sessions[targetID]
		delete(c.sessions, targetID)
	}
	c.mu.Unlock()

	if sess != nil {
		sess.close()
	}

	disposed := false
	if ctxID != "" {
		if _, err := c.callBrowser(ctx, "Target.disposeBrowserContext", map[string]any{
			"browserContextId": ctxID,
		}); err == nil {
			disposed = true
		}
	} else if targetID != "" {
		if _, err := c.callBrowser(ctx, "Target.closeTarget", map[string]any{
			"targetId": targetID,
		}); err == nil {
			disposed = true
		} else if req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL()+"/json/close/"+url.PathEscape(targetID), nil); err == nil {
			if resp, err := c.http.Do(req); err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					disposed = true
				}
			}
		}
	}

	out := map[string]any{
		"ok":             true,
		"closed_project": projectID,
		"found":          ctxID != "" || targetID != "",
		"disposed":       disposed,
	}
	if ctxID != "" {
		out["browser_context_id"] = ctxID
	}
	if targetID != "" {
		out["target_id"] = targetID
	}
	return out, nil
}

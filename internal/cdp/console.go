package cdp

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

// ConsoleSeverity classifies a captured browser console error or warning.
type ConsoleSeverity string

const (
	SeverityError     ConsoleSeverity = "error"
	SeverityWarning   ConsoleSeverity = "warning"
	SeverityException ConsoleSeverity = "exception"
)

// ConsoleErrorEntry captures an error, warning, exception, or Log.entryAdded event.
type ConsoleErrorEntry struct {
	Seq    uint64          `json:"seq"`
	At     time.Time       `json:"at"`
	Source string          `json:"source"`
	Level  ConsoleSeverity `json:"level"`
	Text   string          `json:"text"`
	URL    string          `json:"url,omitempty"`
	Line   int             `json:"line,omitempty"`
}

// ConsoleErrorsOptions configures Client.ConsoleErrors.
type ConsoleErrorsOptions struct {
	TargetID        string
	ProjectID       string
	Limit           int
	IncludeWarnings *bool
	Clear           bool
}

// ConsoleErrorsResult summarizes collected console errors and warnings for a target session.
type ConsoleErrorsResult struct {
	TargetID     string              `json:"target_id"`
	Entries      []ConsoleErrorEntry `json:"entries"`
	Count        int                 `json:"count"`
	ErrorCount   int                 `json:"error_count"`
	WarningCount int                 `json:"warning_count"`
}

// ConsoleErrors ensures Runtime and Log event domains are enabled on the target session
// and returns entries from its bounded per-session error ring buffer.
func (c *Client) ConsoleErrors(ctx context.Context, opts ConsoleErrorsOptions) (ConsoleErrorsResult, error) {
	if err := ctx.Err(); err != nil {
		return ConsoleErrorsResult{}, err
	}
	tid, err := c.resolveTargetID(ctx, strings.TrimSpace(opts.TargetID), strings.TrimSpace(opts.ProjectID))
	if err != nil {
		return ConsoleErrorsResult{}, fmt.Errorf("console errors resolve target: %w", err)
	}
	sess, target, err := c.sessionFor(ctx, tid)
	if err != nil {
		return ConsoleErrorsResult{}, fmt.Errorf("console errors session: %w", err)
	}

	// Best-effort enable Runtime & Log domains if not yet enabled.
	enCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	_, _ = sess.call(enCtx, "Runtime.enable", nil)
	_, _ = sess.call(enCtx, "Log.enable", nil)
	cancel()

	limit := clampInt(opts.Limit, 50, 1, maxCapturedEvents)
	includeWarnings := true
	if opts.IncludeWarnings != nil {
		includeWarnings = *opts.IncludeWarnings
	}

	entries := sess.readConsoleErrors(limit, includeWarnings, opts.Clear)
	var errCount, warnCount int
	for _, e := range entries {
		if e.Level == SeverityWarning {
			warnCount++
		} else {
			errCount++
		}
	}
	return ConsoleErrorsResult{
		TargetID:     target.ID,
		Entries:      entries,
		Count:        len(entries),
		ErrorCount:   errCount,
		WarningCount: warnCount,
	}, nil
}

func (c *Client) callConsoleErrors(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	includeWarnings := argutil.Bool(args, "include_warnings", true)
	opts := ConsoleErrorsOptions{
		TargetID:        targetID,
		ProjectID:       projectID,
		Limit:           argutil.Int(args, "limit", 50, 1, maxCapturedEvents),
		IncludeWarnings: &includeWarnings,
		Clear:           argutil.Bool(args, "clear", false),
	}
	res, err := c.ConsoleErrors(ctx, opts)
	if err != nil {
		return nil, err
	}
	return withProjectID(map[string]any{
		"ok":            true,
		"target_id":     res.TargetID,
		"entries":       res.Entries,
		"count":         res.Count,
		"error_count":   res.ErrorCount,
		"warning_count": res.WarningCount,
	}, projectID), nil
}

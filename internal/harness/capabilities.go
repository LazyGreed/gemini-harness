package harness

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/adaptive"
	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/artifacts"
	"github.com/LazyGreed/gemini-harness/internal/contextmode"
	"github.com/LazyGreed/gemini-harness/internal/continuation"
	"github.com/LazyGreed/gemini-harness/internal/devtools"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
	"github.com/LazyGreed/gemini-harness/internal/hostpath"
	"github.com/LazyGreed/gemini-harness/internal/piext"
	"github.com/LazyGreed/gemini-harness/internal/receipts"
	"github.com/LazyGreed/gemini-harness/internal/routing"
	"github.com/LazyGreed/gemini-harness/internal/semantic"
)

func (app *Application) callContextMode(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "context_mode" {
		return nil, fmt.Errorf("unknown contextmode tool %q", name)
	}
	if app.contextmode == nil {
		return nil, errors.New("contextmode store is unavailable")
	}
	action := argutil.Str(args, "action", "list")
	switch action {
	case "index":
		source := strings.TrimSpace(argutil.Str(args, "source", ""))
		content := argutil.Str(args, "content", "")
		meta := stringMapFromArg(args["metadata"])
		entry, err := app.contextmode.Index(ctx, source, content, meta)
		if err != nil {
			return nil, fmt.Errorf("context_mode index: %w", err)
		}
		return map[string]any{"ok": true, "entry": entry}, nil
	case "query":
		rawIDs := routing.StringValues(args["entry_ids"])
		if singleID := strings.TrimSpace(argutil.Str(args, "entry_id", "")); singleID != "" {
			rawIDs = append(rawIDs, singleID)
		}
		seenIDs := make(map[string]struct{}, len(rawIDs))
		entryIDs := make([]contextmode.EntryID, 0, len(rawIDs))
		for _, id := range rawIDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if _, dup := seenIDs[id]; dup {
				continue
			}
			seenIDs[id] = struct{}{}
			entryIDs = append(entryIDs, contextmode.EntryID(id))
		}
		req := contextmode.QueryRequest{
			Query:        argutil.Str(args, "query", ""),
			EntryIDs:     entryIDs,
			SourcePrefix: argutil.Str(args, "source_prefix", ""),
			MaxHits:      argutil.Int(args, "max_hits", 0, 0, 100),
			MaxBytes:     argutil.Int(args, "max_bytes", 0, 0, 1<<20),
			ContextLines: argutil.Int(args, "context_lines", 0, 0, 50),
		}
		res, err := app.contextmode.Query(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("context_mode query: %w", err)
		}
		return map[string]any{"ok": true, "result": res}, nil
	case "read_range":
		id := contextmode.EntryID(strings.TrimSpace(argutil.Str(args, "entry_id", "")))
		startLine := argutil.Int(args, "start_line", 1, 1, math.MaxInt)
		endLine := argutil.Int(args, "end_line", startLine+99, startLine, math.MaxInt)
		content, err := app.contextmode.ReadRange(ctx, id, startLine, endLine)
		if err != nil {
			return nil, fmt.Errorf("context_mode read_range: %w", err)
		}
		return map[string]any{
			"ok":         true,
			"entry_id":   id.String(),
			"start_line": startLine,
			"end_line":   endLine,
			"content":    content,
		}, nil
	case "list":
		entries, err := app.contextmode.List(ctx)
		if err != nil {
			return nil, fmt.Errorf("context_mode list: %w", err)
		}
		return map[string]any{"ok": true, "entries": entries, "count": len(entries)}, nil
	case "get":
		id := contextmode.EntryID(strings.TrimSpace(argutil.Str(args, "entry_id", "")))
		entry, err := app.contextmode.Get(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("context_mode get: %w", err)
		}
		return map[string]any{"ok": true, "entry": entry}, nil
	case "delete":
		id := contextmode.EntryID(strings.TrimSpace(argutil.Str(args, "entry_id", "")))
		if err := app.contextmode.Delete(ctx, id); err != nil {
			return nil, fmt.Errorf("context_mode delete: %w", err)
		}
		return map[string]any{"ok": true, "deleted": id.String()}, nil
	default:
		return nil, fmt.Errorf("unknown context_mode action %q", action)
	}
}

func (app *Application) callArtifacts(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "artifact_manage" {
		return nil, fmt.Errorf("unknown artifacts tool %q", name)
	}
	if app.artifacts == nil {
		return nil, errors.New("artifact store is unavailable")
	}
	action := argutil.Str(args, "action", "list")
	switch action {
	case "put":
		rawKind := strings.TrimSpace(argutil.Str(args, "kind", string(artifacts.KindOther)))
		kind, err := artifacts.ParseKind(rawKind)
		if err != nil {
			return nil, fmt.Errorf("artifact_manage put: %w", err)
		}
		var data []byte
		if b64 := argutil.Str(args, "content_base64", ""); b64 != "" {
			data, err = base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return nil, fmt.Errorf("artifact_manage put: decode content_base64: %w", err)
			}
		} else {
			data = []byte(argutil.Str(args, "content", ""))
		}
		art, err := app.artifacts.Put(ctx, artifacts.PutRequest{
			ID:        artifacts.ArtifactID(strings.TrimSpace(argutil.Str(args, "artifact_id", ""))),
			Name:      argutil.Str(args, "name", ""),
			Kind:      kind,
			MIMEType:  argutil.Str(args, "mime_type", ""),
			Data:      data,
			Labels:    stringMapFromArg(args["labels"]),
			SessionID: argutil.Str(args, "session_id", ""),
		})
		if err != nil {
			return nil, fmt.Errorf("artifact_manage put: %w", err)
		}
		return map[string]any{"ok": true, "artifact": art}, nil
	case "get":
		id := artifacts.ArtifactID(strings.TrimSpace(argutil.Str(args, "artifact_id", "")))
		art, err := app.artifacts.Get(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("artifact_manage get: %w", err)
		}
		return map[string]any{"ok": true, "artifact": art}, nil
	case "read":
		id := artifacts.ArtifactID(strings.TrimSpace(argutil.Str(args, "artifact_id", "")))
		maxBytes := int64(argutil.Int(args, "max_bytes", 65536, 1, 10<<20))
		data, truncated, err := app.artifacts.Read(ctx, id, maxBytes)
		if err != nil {
			return nil, fmt.Errorf("artifact_manage read: %w", err)
		}
		resp := map[string]any{
			"ok":          true,
			"artifact_id": id.String(),
			"size":        len(data),
			"truncated":   truncated,
		}
		if utf8.Valid(data) {
			resp["content"] = string(data)
			resp["encoding"] = "utf-8"
		} else {
			resp["content_base64"] = base64.StdEncoding.EncodeToString(data)
			resp["encoding"] = "base64"
		}
		return resp, nil
	case "list":
		filter := artifacts.ListFilter{
			SessionID:  argutil.Str(args, "session_id", ""),
			NamePrefix: argutil.Str(args, "name_prefix", ""),
			Labels:     stringMapFromArg(args["labels"]),
			Limit:      argutil.Int(args, "limit", 0, 0, 1000),
		}
		if rawKind := strings.TrimSpace(argutil.Str(args, "kind", "")); rawKind != "" {
			kind, err := artifacts.ParseKind(rawKind)
			if err != nil {
				return nil, fmt.Errorf("artifact_manage list: %w", err)
			}
			filter.Kind = kind
		}
		items, err := app.artifacts.List(ctx, filter)
		if err != nil {
			return nil, fmt.Errorf("artifact_manage list: %w", err)
		}
		return map[string]any{"ok": true, "artifacts": items, "count": len(items)}, nil
	case "delete":
		id := artifacts.ArtifactID(strings.TrimSpace(argutil.Str(args, "artifact_id", "")))
		if err := app.artifacts.Delete(ctx, id); err != nil {
			return nil, fmt.Errorf("artifact_manage delete: %w", err)
		}
		return map[string]any{"ok": true, "deleted": id.String()}, nil
	default:
		return nil, fmt.Errorf("unknown artifact_manage action %q", action)
	}
}

func (app *Application) ensureSemanticIndex(ctx context.Context) error {
	app.semanticMu.Lock()
	defer app.semanticMu.Unlock()
	if app.semanticReady {
		return nil
	}
	if _, err := app.semantic.Refresh(ctx); err != nil {
		return fmt.Errorf("semantic index initial refresh: %w", err)
	}
	app.semanticReady = true
	return nil
}

func (app *Application) callSemantic(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "semantic_nav" {
		return nil, fmt.Errorf("unknown semantic tool %q", name)
	}
	if app.semantic == nil {
		return nil, errors.New("semantic index is unavailable")
	}
	action := argutil.Str(args, "action", "symbols")
	if action == "refresh" {
		app.semanticMu.Lock()
		stats, err := app.semantic.Refresh(ctx)
		if err == nil {
			app.semanticReady = true
		}
		app.semanticMu.Unlock()
		if err != nil {
			return nil, fmt.Errorf("semantic_nav refresh: %w", err)
		}
		return map[string]any{"ok": true, "stats": stats}, nil
	}
	if err := app.ensureSemanticIndex(ctx); err != nil {
		return nil, err
	}
	limit := argutil.Int(args, "limit", 50, 1, 500)
	switch action {
	case "symbols":
		query := argutil.Str(args, "query", "")
		kind := semantic.SymbolKind(strings.TrimSpace(argutil.Str(args, "kind", "")))
		syms := app.semantic.Symbols(query, kind, limit)
		return map[string]any{"ok": true, "symbols": syms, "count": len(syms)}, nil
	case "references":
		sym := strings.TrimSpace(argutil.Str(args, "symbol", ""))
		if sym == "" {
			sym = strings.TrimSpace(argutil.Str(args, "query", ""))
		}
		if sym == "" {
			return nil, errors.New("semantic_nav references: symbol is required")
		}
		refs := app.semantic.References(sym, limit)
		return map[string]any{"ok": true, "symbol": sym, "references": refs, "count": len(refs)}, nil
	case "dependencies":
		target := strings.TrimSpace(argutil.Str(args, "path", ""))
		if target == "" {
			return nil, errors.New("semantic_nav dependencies: path is required")
		}
		imports, dependents := app.semantic.Dependencies(target)
		return map[string]any{
			"ok":         true,
			"path":       target,
			"imports":    imports,
			"dependents": dependents,
		}, nil
	case "affected_files":
		changed := routing.StringValues(args["changed_paths"])
		if len(changed) == 0 {
			if p := strings.TrimSpace(argutil.Str(args, "path", "")); p != "" {
				changed = []string{p}
			}
		}
		if len(changed) == 0 {
			return nil, errors.New("semantic_nav affected_files: changed_paths or path is required")
		}
		affected := app.semantic.AffectedFiles(changed)
		return map[string]any{"ok": true, "affected": affected}, nil
	default:
		return nil, fmt.Errorf("unknown semantic_nav action %q", action)
	}
}

func (app *Application) callMachineRoute(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "machine_route" {
		return nil, fmt.Errorf("unknown machine_route tool %q", name)
	}
	if app.machines == nil || app.machineExec == nil {
		return nil, errors.New("machine routing is unavailable")
	}
	action := argutil.Str(args, "action", "list")
	switch action {
	case "list":
		tag := strings.TrimSpace(argutil.Str(args, "tag", ""))
		var specs []routing.MachineSpec
		if tag != "" {
			specs = app.machines.ResolveByTag(tag)
		} else {
			specs = app.machines.List()
		}
		return map[string]any{"ok": true, "machines": specs, "count": len(specs)}, nil
	case "register":
		spec := routing.MachineSpec{
			ID:            routing.MachineID(strings.TrimSpace(argutil.Str(args, "machine_id", ""))),
			Label:         argutil.Str(args, "label", ""),
			Transport:     routing.MachineTransport(strings.TrimSpace(argutil.Str(args, "transport", string(routing.TransportLocal)))),
			Host:          argutil.Str(args, "host", ""),
			User:          argutil.Str(args, "user", ""),
			Port:          argutil.Int(args, "port", 0, 0, 65535),
			WorkspaceRoot: argutil.Str(args, "workspace_root", ""),
			Tags:          routing.StringValues(args["tags"]),
			Enabled:       argutil.Bool(args, "enabled", true),
		}
		if err := app.machines.Register(spec); err != nil {
			return nil, fmt.Errorf("machine_route register: %w", err)
		}
		return map[string]any{"ok": true, "machine": spec}, nil
	case "unregister":
		id := routing.MachineID(strings.TrimSpace(argutil.Str(args, "machine_id", "")))
		if err := app.machines.Unregister(id); err != nil {
			return nil, fmt.Errorf("machine_route unregister: %w", err)
		}
		return map[string]any{"ok": true, "unregistered": string(id)}, nil
	case "exec":
		timeoutSec := argutil.Int(args, "timeout_sec", app.Config().DefaultTimeoutSec, 1, app.Config().MaxTimeoutSec)
		req := routing.ExecRequest{
			MachineID: routing.MachineID(strings.TrimSpace(argutil.Str(args, "machine_id", ""))),
			Command:   argutil.Str(args, "command", ""),
			Args:      routing.StringValues(args["args"]),
			WorkDir:   argutil.Str(args, "work_dir", ""),
			Env:       routing.StringValues(args["env"]),
			Stdin:     argutil.Str(args, "stdin", ""),
			Timeout:   time.Duration(timeoutSec) * time.Second,
		}
		res, err := app.machineExec.Execute(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("machine_route exec: %w", err)
		}
		return map[string]any{
			"ok":          res.ExitCode == 0,
			"machine_id":  string(res.MachineID),
			"transport":   string(res.Transport),
			"exit_code":   res.ExitCode,
			"stdout":      res.Stdout,
			"stderr":      res.Stderr,
			"duration_ms": res.Duration.Milliseconds(),
		}, nil
	default:
		return nil, fmt.Errorf("unknown machine_route action %q", action)
	}
}

func (app *Application) callContinuation(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "account_continuation" {
		return nil, fmt.Errorf("unknown continuation tool %q", name)
	}
	if app.continuation == nil {
		return nil, errors.New("continuation store is unavailable")
	}
	principal := continuation.AccountID(strings.TrimSpace(gateway.Principal(ctx)))
	action := argutil.Str(args, "action", "list")
	switch action {
	case "create":
		now := time.Now().UTC()
		ttlSec := argutil.Int(args, "ttl_sec", 3600, 60, 86400*30)
		sourceAccount := continuation.AccountID(strings.TrimSpace(argutil.Str(args, "source_account", "")))
		if principal != "" {
			if sourceAccount != "" && sourceAccount != principal {
				return nil, fmt.Errorf("account_continuation create: %w: source_account %q does not match principal %q", continuation.ErrUnauthorizedAccount, sourceAccount, principal)
			}
			sourceAccount = principal
		}
		bundle := continuation.ContinuationBundle{
			ID:            continuation.ContinuationID(strings.TrimSpace(argutil.Str(args, "continuation_id", ""))),
			SourceAccount: sourceAccount,
			TargetAccount: continuation.AccountID(strings.TrimSpace(argutil.Str(args, "target_account", ""))),
			CreatedAt:     now,
			ExpiresAt:     now.Add(time.Duration(ttlSec) * time.Second),
			ProjectID:     strings.TrimSpace(argutil.Str(args, "project_id", "")),
			Branch:        argutil.Str(args, "branch", ""),
			CommitSHA:     argutil.Str(args, "commit_sha", ""),
			Summary:       argutil.Str(args, "summary", ""),
			OpenTasks:     routing.StringValues(args["open_tasks"]),
			ArtifactIDs:   routing.StringValues(args["artifact_ids"]),
			ReceiptIDs:    routing.StringValues(args["receipt_ids"]),
			NextActions:   routing.StringValues(args["next_actions"]),
		}
		created, err := app.continuation.Create(bundle)
		if err != nil {
			return nil, fmt.Errorf("account_continuation create: %w", err)
		}
		return map[string]any{"ok": true, "bundle": created}, nil
	case "get":
		id := continuation.ContinuationID(strings.TrimSpace(argutil.Str(args, "continuation_id", "")))
		bundle, err := app.continuation.Get(id)
		if err != nil {
			return nil, fmt.Errorf("account_continuation get: %w", err)
		}
		if principal != "" && bundle.SourceAccount != principal && bundle.TargetAccount != principal {
			return nil, fmt.Errorf("account_continuation get: %w: principal %q is not authorized for bundle %q", continuation.ErrUnauthorizedAccount, principal, id)
		}
		return map[string]any{"ok": true, "bundle": bundle}, nil
	case "consume":
		id := continuation.ContinuationID(strings.TrimSpace(argutil.Str(args, "continuation_id", "")))
		reqActor := continuation.AccountID(strings.TrimSpace(argutil.Str(args, "actor_account", "")))
		reqTarget := continuation.AccountID(strings.TrimSpace(argutil.Str(args, "target_account", "")))
		actor := reqActor
		if actor == "" {
			actor = reqTarget
		}
		if principal != "" {
			if reqActor != "" && reqActor != principal {
				return nil, fmt.Errorf("account_continuation consume: %w: actor_account %q does not match principal %q", continuation.ErrUnauthorizedAccount, reqActor, principal)
			}
			if reqTarget != "" && reqTarget != principal {
				return nil, fmt.Errorf("account_continuation consume: %w: target_account %q does not match principal %q", continuation.ErrUnauthorizedAccount, reqTarget, principal)
			}
			actor = principal
		}
		bundle, err := app.continuation.Consume(id, actor)
		if err != nil {
			return nil, fmt.Errorf("account_continuation consume: %w", err)
		}
		return map[string]any{"ok": true, "bundle": bundle}, nil
	case "revoke":
		id := continuation.ContinuationID(strings.TrimSpace(argutil.Str(args, "continuation_id", "")))
		reqActor := continuation.AccountID(strings.TrimSpace(argutil.Str(args, "actor_account", "")))
		reqSource := continuation.AccountID(strings.TrimSpace(argutil.Str(args, "source_account", "")))
		actor := reqActor
		if actor == "" {
			actor = reqSource
		}
		if principal != "" {
			if reqActor != "" && reqActor != principal {
				return nil, fmt.Errorf("account_continuation revoke: %w: actor_account %q does not match principal %q", continuation.ErrUnauthorizedAccount, reqActor, principal)
			}
			if reqSource != "" && reqSource != principal {
				return nil, fmt.Errorf("account_continuation revoke: %w: source_account %q does not match principal %q", continuation.ErrUnauthorizedAccount, reqSource, principal)
			}
			actor = principal
		}
		bundle, err := app.continuation.Revoke(id, actor)
		if err != nil {
			return nil, fmt.Errorf("account_continuation revoke: %w", err)
		}
		return map[string]any{"ok": true, "bundle": bundle}, nil
	case "list":
		filter := continuation.ListFilter{
			SourceAccount: continuation.AccountID(strings.TrimSpace(argutil.Str(args, "source_account", ""))),
			TargetAccount: continuation.AccountID(strings.TrimSpace(argutil.Str(args, "target_account", ""))),
			ProjectID:     strings.TrimSpace(argutil.Str(args, "project_id", "")),
			Status:        continuation.BundleStatus(strings.TrimSpace(argutil.Str(args, "status", ""))),
		}
		bundles, err := app.continuation.List(filter)
		if err != nil {
			return nil, fmt.Errorf("account_continuation list: %w", err)
		}
		if principal != "" {
			scoped := make([]continuation.ContinuationBundle, 0, len(bundles))
			for _, b := range bundles {
				if b.SourceAccount == principal || b.TargetAccount == principal {
					scoped = append(scoped, b)
				}
			}
			bundles = scoped
		}
		return map[string]any{"ok": true, "bundles": bundles, "count": len(bundles)}, nil
	default:
		return nil, fmt.Errorf("unknown account_continuation action %q", action)
	}
}

func (app *Application) callAdaptive(_ context.Context, name string, args map[string]any) (any, error) {
	if name != "adaptive_plan" {
		return nil, fmt.Errorf("unknown adaptive tool %q", name)
	}
	if app.adaptive == nil {
		return nil, errors.New("adaptive planner is unavailable")
	}
	var pref adaptive.Strategy
	if rawPref := strings.TrimSpace(argutil.Str(args, "caller_preference", "")); rawPref != "" {
		parsed, err := adaptive.ParseStrategy(rawPref)
		if err != nil {
			return nil, fmt.Errorf("adaptive_plan: %w", err)
		}
		pref = parsed
	}
	rawHints := routing.StringValues(args["hints"])
	hints := make([]adaptive.Hint, 0, len(rawHints))
	for _, h := range rawHints {
		hints = append(hints, adaptive.Hint(h))
	}
	profile := adaptive.RequestProfile{
		ToolName:          argutil.Str(args, "tool_name", ""),
		Command:           argutil.Str(args, "command", ""),
		EstimatedMS:       int64(argutil.Int(args, "estimated_ms", 0, 0, math.MaxInt)),
		ItemCount:         argutil.Int(args, "item_count", 0, 0, math.MaxInt),
		CallerPreference:  pref,
		BackgroundAllowed: argutil.Bool(args, "background_allowed", true),
		Batchable:         argutil.Bool(args, "batchable", false),
		Hints:             hints,
	}
	decision := app.adaptive.Decide(profile)
	return map[string]any{
		"ok":          true,
		"decision":    decision,
		"timeout_sec": int(decision.Timeout.Seconds()),
	}, nil
}

func (app *Application) callPiCompat(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "pi_compat" {
		return nil, fmt.Errorf("unknown pi_compat tool %q", name)
	}
	rawPath := strings.TrimSpace(argutil.Str(args, "path", ""))
	if rawPath == "" {
		return nil, errors.New("pi_compat: path is required")
	}
	resolved, err := hostpath.Resolve(app.Config().WorkspaceRoot, rawPath, true)
	if err != nil {
		return nil, fmt.Errorf("pi_compat path: %w", err)
	}
	report, err := piext.VerifyPackageCompat(ctx, resolved)
	if err != nil {
		return nil, fmt.Errorf("pi_compat: %w", err)
	}
	return map[string]any{"ok": true, "report": report}, nil
}

func (app *Application) attachEditReceipt(tool string, changedFiles []string, dur time.Duration, out map[string]any) {
	if app.receipts == nil || out == nil {
		return
	}
	failed := false
	if okVal, hasOK := out["ok"].(bool); hasOK && !okVal {
		failed = true
	}
	rec, err := app.receipts.BuildEditReceipt(receipts.EditInput{
		Tool:         tool,
		Duration:     dur,
		ChangedFiles: changedFiles,
		Failed:       failed,
	})
	if err != nil {
		log.Printf("build edit receipt failed for %s: %v", tool, err)
		return
	}
	out["receipt"] = rec
}

func (app *Application) attachCommandReceipt(tool, command string, dur time.Duration, res any) {
	if app.receipts == nil {
		return
	}
	m, ok := res.(map[string]any)
	if !ok {
		return
	}
	exitCode := argutil.Int(m, "exit_code", 0, math.MinInt, math.MaxInt)
	timedOut := argutil.Bool(m, "timed_out", false)
	combined := argutil.Str(m, "stdout", "")
	if stderr := argutil.Str(m, "stderr", ""); stderr != "" {
		if combined != "" {
			combined += "\n"
		}
		combined += stderr
	}
	rec, err := app.receipts.BuildCommandReceipt(receipts.CommandInput{
		Tool:     tool,
		Command:  command,
		Duration: dur,
		ExitCode: exitCode,
		RawLog:   []byte(combined),
		TimedOut: timedOut,
	})
	if err != nil {
		log.Printf("build command receipt failed for %s: %v", tool, err)
		return
	}
	m["receipt"] = rec
}

func (app *Application) wrapTestRunWithReceipt(res devtools.TestRunResult) map[string]any {
	out := map[string]any{
		"ok":           res.OK,
		"runner":       res.Runner,
		"command":      res.Command,
		"exit_code":    res.ExitCode,
		"duration_sec": res.DurationSec,
		"passed":       res.Passed,
		"failed":       res.Failed,
		"summary":      res.Summary,
	}
	if len(res.FailedTests) > 0 {
		out["failed_tests"] = res.FailedTests
	}
	if res.FailureTail != "" {
		out["failure_tail"] = res.FailureTail
	}
	if app.receipts != nil {
		rec, err := app.receipts.BuildTestReceipt(receipts.TestInput{
			Tool:           "test_run",
			Command:        res.Command,
			Duration:       time.Duration(res.DurationSec * float64(time.Second)),
			ExitCode:       res.ExitCode,
			Passed:         res.Passed,
			Failed:         res.Failed,
			FailureSummary: res.FailureTail,
			RawLog:         []byte(res.FailureTail),
		})
		if err != nil {
			log.Printf("build test receipt failed: %v", err)
		} else {
			out["receipt"] = rec
		}
	}
	return out
}

func stringMapFromArg(raw any) map[string]string {
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if s, ok := v.(string); ok {
			out[k] = s
		} else if v != nil {
			out[k] = fmt.Sprint(v)
		}
	}
	return out
}

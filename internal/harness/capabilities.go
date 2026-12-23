package harness

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"log"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/adaptive"
	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/artifacts"
	"github.com/LazyGreed/gemini-harness/internal/contextmode"
	"github.com/LazyGreed/gemini-harness/internal/devtools"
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
		if app.secretVault != nil && app.SecretMaskingEnabled() {
			content = app.maskText(content)
			if source != "" {
				source = app.maskText(source)
			}
			for k, v := range meta {
				meta[k] = app.maskText(v)
			}
		}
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
		maxBytes := argutil.Int(args, "max_bytes", 0, 0, 1<<20)
		maxOut := argutil.Int(args, "max_output_chars", 0, 0, 1<<20)
		if maxOut > 0 && (maxBytes == 0 || maxOut < maxBytes) {
			maxBytes = maxOut
		}
		if maxBytes == 0 {
			if cfgCap := app.Config().MaxOutputChars; cfgCap > 0 && cfgCap < 1<<20 {
				maxBytes = cfgCap
			}
		}
		var sincePtr, untilPtr *time.Time
		if rawSince := strings.TrimSpace(argutil.Str(args, "since", "")); rawSince != "" {
			ts, err := time.Parse(time.RFC3339Nano, rawSince)
			if err != nil {
				return nil, fmt.Errorf("context_mode query: invalid since %q: %w", rawSince, err)
			}
			u := ts.UTC()
			sincePtr = &u
		}
		if rawUntil := strings.TrimSpace(argutil.Str(args, "until", "")); rawUntil != "" {
			ts, err := time.Parse(time.RFC3339Nano, rawUntil)
			if err != nil {
				return nil, fmt.Errorf("context_mode query: invalid until %q: %w", rawUntil, err)
			}
			u := ts.UTC()
			untilPtr = &u
		}
		req := contextmode.QueryRequest{
			Query:        argutil.Str(args, "query", ""),
			EntryIDs:     entryIDs,
			SourcePrefix: argutil.Str(args, "source_prefix", ""),
			Since:        sincePtr,
			Until:        untilPtr,
			MaxHits:      argutil.Int(args, "max_hits", 0, 0, 100),
			MaxBytes:     maxBytes,
			ContextLines: argutil.Int(args, "context_lines", 0, 0, 50),
			Regex:        argutil.Bool(args, "regex", false),
			LineNumbers:  contextmode.BoolPtr(argutil.Bool(args, "line_numbers", true)),
		}
		res, err := app.contextmode.Query(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("context_mode query: %w", err)
		}
		return map[string]any{"ok": true, "result": res}, nil
	case "recall":
		var sincePtr, untilPtr *time.Time
		if rawSince := strings.TrimSpace(argutil.Str(args, "since", "")); rawSince != "" {
			ts, err := time.Parse(time.RFC3339Nano, rawSince)
			if err != nil {
				return nil, fmt.Errorf("context_mode recall: invalid since %q: %w", rawSince, err)
			}
			u := ts.UTC()
			sincePtr = &u
		}
		if rawUntil := strings.TrimSpace(argutil.Str(args, "until", "")); rawUntil != "" {
			ts, err := time.Parse(time.RFC3339Nano, rawUntil)
			if err != nil {
				return nil, fmt.Errorf("context_mode recall: invalid until %q: %w", rawUntil, err)
			}
			u := ts.UTC()
			untilPtr = &u
		}
		req := contextmode.RecallRequest{
			Since:           sincePtr,
			Until:           untilPtr,
			SinceExpr:       argutil.Str(args, "since_expr", ""),
			SourcePrefix:    argutil.Str(args, "source_prefix", ""),
			Query:           argutil.Str(args, "query", ""),
			Regex:           argutil.Bool(args, "regex", false),
			MaxSamples:      argutil.Int(args, "max_samples", 0, 0, 32),
			MaxExcerptBytes: argutil.Int(args, "max_excerpt_bytes", 0, 0, 1<<16),
		}
		res, err := app.contextmode.RecallWindow(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("context_mode recall: %w", err)
		}
		return map[string]any{"ok": true, "result": res}, nil
	case "compact":
		rawIDs := routing.StringValues(args["entry_ids"])
		if singleID := strings.TrimSpace(argutil.Str(args, "entry_id", "")); singleID != "" {
			rawIDs = append(rawIDs, singleID)
		}
		entryIDs := make([]contextmode.EntryID, 0, len(rawIDs))
		for _, id := range rawIDs {
			if id = strings.TrimSpace(id); id != "" {
				entryIDs = append(entryIDs, contextmode.EntryID(id))
			}
		}
		req := contextmode.CompactRequest{
			SourcePrefix:    argutil.Str(args, "source_prefix", ""),
			EntryIDs:        entryIDs,
			KeepRecent:      argutil.Int(args, "keep_recent", 0, 0, 100),
			MaxSummaryBytes: argutil.Int(args, "max_summary_bytes", 0, 0, 1<<20),
			DigestSource:    argutil.Str(args, "digest_source", ""),
		}
		res, err := app.contextmode.CompactSequence(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("context_mode compact: %w", err)
		}
		return map[string]any{"ok": true, "result": res}, nil
	case "read_range":
		id := contextmode.EntryID(strings.TrimSpace(argutil.Str(args, "entry_id", "")))
		startLine := argutil.Int(args, "start_line", 1, 1, math.MaxInt)
		endLine := argutil.Int(args, "end_line", startLine+99, startLine, math.MaxInt)
		budget := 0
		if v, ok := argutil.OptionalInt(args, "max_output_chars", 256, 1<<20); ok {
			budget = v
		}
		if v, ok := argutil.OptionalInt(args, "max_bytes", 256, 1<<20); ok && (budget == 0 || v < budget) {
			budget = v
		}
		if budget == 0 {
			budget = app.Config().MaxOutputChars
			if budget <= 0 {
				budget = 12000
			}
			budget = max(256, min(budget, 1<<20))
		}
		res, err := app.contextmode.ReadRangeBounded(ctx, id, startLine, endLine, contextmode.ReadRangeOptions{
			LineNumbers: contextmode.BoolPtr(argutil.Bool(args, "line_numbers", true)),
			MaxBytes:    budget,
		})
		if err != nil {
			return nil, fmt.Errorf("context_mode read_range: %w", err)
		}
		out := map[string]any{
			"ok":          true,
			"entry_id":    id.String(),
			"start_line":  res.StartLine,
			"end_line":    res.EndLine,
			"total_lines": res.TotalLines,
			"content":     res.Content,
		}
		if res.Truncated {
			out["truncated"] = true
			out["max_output_chars"] = budget
			if res.NextStartLine > 0 {
				out["next_start_line"] = res.NextStartLine
			}
		}
		return out, nil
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

func (app *Application) resolveExternalSemanticRoot(absPath string) string {
	clean := filepath.Clean(absPath)
	info, err := os.Stat(clean)
	if err == nil && info.IsDir() {
		return clean
	}
	dir := filepath.Dir(clean)
	cur := dir
	for {
		for _, marker := range []string{".git", "go.mod", "package.json", "pyproject.toml", "Cargo.toml"} {
			if _, err := os.Stat(filepath.Join(cur, marker)); err == nil {
				return cur
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return dir
}

func (app *Application) semanticIndexForPath(ctx context.Context, rawPath string, forceRefresh bool) (*semantic.Index, string, string, *semantic.IndexStats, error) {
	wsRoot := filepath.Clean(app.Config().WorkspaceRoot)
	trimmed := strings.TrimSpace(rawPath)
	if !app.ExecutionMode().IsHost() {
		if trimmed != "" {
			resolved, err := hostpath.Resolve(wsRoot, trimmed, false)
			if err != nil {
				return nil, "", "", nil, fmt.Errorf("semantic_nav path escapes workspace root in sandbox mode: %w", err)
			}
			canonicalRoot := wsRoot
			if evalRoot, err := filepath.EvalSymlinks(wsRoot); err == nil {
				canonicalRoot = evalRoot
			}
			if rel, relErr := filepath.Rel(canonicalRoot, resolved); relErr == nil {
				trimmed = filepath.ToSlash(filepath.Clean(rel))
			} else {
				trimmed = resolved
			}
		}
	} else if trimmed != "" && filepath.IsAbs(trimmed) {
		clean := filepath.Clean(trimmed)
		rel, relErr := filepath.Rel(wsRoot, clean)
		outsideWS := relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
		if outsideWS {
			extRoot := app.resolveExternalSemanticRoot(clean)
			app.semanticMu.Lock()
			if app.externalSemantic == nil {
				app.externalSemantic = make(map[string]*semantic.Index)
			}
			idx := app.externalSemantic[extRoot]
			created := false
			if idx == nil {
				var err error
				idx, err = semantic.NewIndex(semantic.IndexOptions{Root: extRoot})
				if err != nil {
					app.semanticMu.Unlock()
					return nil, "", "", nil, fmt.Errorf("semantic_nav external index %s: %w", extRoot, err)
				}
				app.externalSemantic[extRoot] = idx
				created = true
			}
			var statsPtr *semantic.IndexStats
			if created || forceRefresh {
				stats, err := idx.Refresh(ctx)
				if err != nil {
					if created {
						delete(app.externalSemantic, extRoot)
					}
					app.semanticMu.Unlock()
					return nil, "", "", nil, fmt.Errorf("semantic_nav external index refresh %s: %w", extRoot, err)
				}
				statsPtr = &stats
			}
			app.semanticMu.Unlock()
			relFilter := "."
			if r, err := filepath.Rel(extRoot, clean); err == nil {
				relFilter = filepath.ToSlash(filepath.Clean(r))
			}
			return idx, extRoot, relFilter, statsPtr, nil
		}
	}
	if forceRefresh {
		app.semanticMu.Lock()
		stats, err := app.semantic.Refresh(ctx)
		if err == nil {
			app.semanticReady = true
		}
		app.semanticMu.Unlock()
		if err != nil {
			return nil, "", "", nil, fmt.Errorf("semantic_nav refresh: %w", err)
		}
		return app.semantic, wsRoot, trimmed, &stats, nil
	}
	if err := app.ensureSemanticIndex(ctx); err != nil {
		return nil, "", "", nil, err
	}
	return app.semantic, wsRoot, trimmed, nil, nil
}

func (app *Application) callSemantic(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "semantic_nav" {
		return nil, fmt.Errorf("unknown semantic tool %q", name)
	}
	if app.semantic == nil {
		return nil, errors.New("semantic index is unavailable")
	}
	action := argutil.Str(args, "action", "symbols")
	rawPath := strings.TrimSpace(argutil.Str(args, "path", ""))
	if action == "refresh" {
		_, root, _, stats, err := app.semanticIndexForPath(ctx, rawPath, true)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "root": root, "stats": stats}, nil
	}
	probePath := rawPath
	if probePath == "" && action == "affected_files" {
		if changed := routing.StringValues(args["changed_paths"]); len(changed) > 0 {
			probePath = strings.TrimSpace(changed[0])
		}
	}
	idx, indexRoot, resolvedFilter, autoStats, err := app.semanticIndexForPath(ctx, probePath, false)
	if err != nil {
		return nil, err
	}
	limit := argutil.Int(args, "limit", 50, 1, 500)
	switch action {
	case "symbols":
		query := argutil.Str(args, "query", "")
		kind := semantic.SymbolKind(strings.TrimSpace(argutil.Str(args, "kind", "")))
		pathFilter := resolvedFilter
		if pathFilter != "" {
			cleanFilter := filepath.ToSlash(filepath.Clean(pathFilter))
			if filepath.IsAbs(cleanFilter) {
				if rel, err := filepath.Rel(indexRoot, cleanFilter); err == nil {
					cleanFilter = filepath.ToSlash(filepath.Clean(rel))
				}
			}
			pathFilter = strings.TrimPrefix(cleanFilter, "./")
		}
		syms := idx.SymbolsInPath(query, pathFilter, kind, limit)
		resp := map[string]any{"ok": true, "symbols": syms, "count": len(syms)}
		if autoStats != nil {
			resp["auto_indexed"] = true
			resp["indexed_root"] = indexRoot
		}
		return resp, nil
	case "references":
		sym := strings.TrimSpace(argutil.Str(args, "symbol", ""))
		if sym == "" {
			sym = strings.TrimSpace(argutil.Str(args, "query", ""))
		}
		if sym == "" {
			return nil, errors.New("semantic_nav references: symbol is required")
		}
		var refs []semantic.Reference
		if resolvedFilter != "" {
			refFilter := filepath.ToSlash(filepath.Clean(resolvedFilter))
			if filepath.IsAbs(refFilter) {
				if rel, err := filepath.Rel(indexRoot, refFilter); err == nil {
					refFilter = filepath.ToSlash(filepath.Clean(rel))
				}
			}
			refs = idx.ReferencesInPath(sym, refFilter, limit)
		} else {
			refs = idx.References(sym, limit)
		}
		resp := map[string]any{"ok": true, "symbol": sym, "references": refs, "count": len(refs)}
		if autoStats != nil {
			resp["auto_indexed"] = true
			resp["indexed_root"] = indexRoot
		}
		return resp, nil
	case "dependencies":
		target := resolvedFilter
		if target == "" {
			return nil, errors.New("semantic_nav dependencies: path is required")
		}
		imports, dependents := idx.Dependencies(target)
		return map[string]any{
			"ok":         true,
			"path":       target,
			"imports":    imports,
			"dependents": dependents,
		}, nil
	case "affected_files":
		changed := routing.StringValues(args["changed_paths"])
		if len(changed) == 0 {
			if resolvedFilter != "" && resolvedFilter != "." {
				changed = []string{resolvedFilter}
			}
		} else {
			for i, c := range changed {
				if filepath.IsAbs(c) {
					if rel, err := filepath.Rel(indexRoot, c); err == nil {
						changed[i] = filepath.ToSlash(filepath.Clean(rel))
					}
				}
			}
		}
		if len(changed) == 0 {
			return nil, errors.New("semantic_nav affected_files: changed_paths or path is required")
		}
		affected := idx.AffectedFiles(changed)
		return map[string]any{"ok": true, "affected": affected}, nil
	default:
		return nil, fmt.Errorf("unknown semantic_nav action %q", action)
	}
}

func (app *Application) callMachineRoute(ctx context.Context, name string, args map[string]any) (any, error) {
	if name != "machine_route" {
		return nil, fmt.Errorf("unknown machine_route tool %q", name)
	}
	if !app.Config().AllowMachineRoute {
		return nil, errors.New("machine_route is disabled by allow_machine_route=false policy (set allow_machine_route = true in config.toml to enable)")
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
		wsRoot := strings.TrimSpace(argutil.Str(args, "workspace_root", ""))
		transport := routing.MachineTransport(strings.TrimSpace(argutil.Str(args, "transport", string(routing.TransportLocal))))
		if transport == routing.TransportLocal && wsRoot == "" {
			wsRoot = app.Config().WorkspaceRoot
		}
		spec := routing.MachineSpec{
			ID:            routing.MachineID(strings.TrimSpace(argutil.Str(args, "machine_id", ""))),
			Label:         argutil.Str(args, "label", ""),
			Transport:     transport,
			Host:          argutil.Str(args, "host", ""),
			User:          argutil.Str(args, "user", ""),
			Port:          argutil.Int(args, "port", 0, 0, 65535),
			WorkspaceRoot: wsRoot,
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
		if spec, resolveErr := app.machines.Resolve(req.MachineID); resolveErr == nil && spec.Transport == routing.TransportSSH && !app.Config().AllowNetwork {
			return nil, errors.New("machine_route exec: ssh execution is disabled by allow_network=false policy")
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
	resolved, err := hostpath.Resolve(app.Config().WorkspaceRoot, rawPath, app.ExecutionMode().IsHost())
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

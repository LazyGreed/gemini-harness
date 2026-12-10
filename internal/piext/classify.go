package piext

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

type classifyManifest struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Keywords    []string `json:"keywords"`
	Main        string   `json:"main"`
	Extensions  []string `json:"extensions"`
	Pi          struct {
		Extensions []string `json:"extensions"`
		Skills     []string `json:"skills"`
		Hooks      []string `json:"hooks"`
		Tools      []string `json:"tools"`
		APIs       []string `json:"apis"`
	} `json:"pi"`
}

var (
	reRegisterToolName = regexp.MustCompile(`(?s)\b(?:pi\.)?registerTool\s*\(\s*\{[^}]*?\bname\s*:\s*['"]([^'"]+)['"]`)
	reDefineToolName   = regexp.MustCompile(`(?s)\b(?:defineTool|tool)\s*\(\s*\{[^}]*?\bname\s*:\s*['"]([^'"]+)['"]`)
	reExportSymbol     = regexp.MustCompile(`\bexport\s+(?:async\s+)?(?:function|const|let|var|class)\s+([A-Za-z0-9_$]+)`)
	reAgentLoopCall    = regexp.MustCompile(`\b(?:pi\.(?:registerProvider|registerModel|sendUserMessage)|(?:ctx|context)\.(?:newSession|fork|compact))\s*\(`)
	reStrictTUICall    = regexp.MustCompile(`\bpi\.(?:registerWidget|registerPanel|registerTheme|registerCommandPalette|setEditorComponent|registerTuiComponent)\s*\(`)
	rePkgTUICall       = regexp.MustCompile(`\b(?:pi\.(?:registerTuiComponent|registerComponent|registerEntryRenderer|registerMessageRenderer|registerWidget|registerPanel|registerTheme|registerCommandPalette|setEditorComponent)|(?:pi|ctx|context)\.ui\.(?:custom|setFooter|setHeader|setEditorComponent|onTerminalInput))\s*\(`)
	reNonWordToken     = regexp.MustCompile(`[^a-z0-9]+`)
)

var subagentToolNames = map[string]struct{}{
	"agent":          {},
	"subagent":       {},
	"subagents":      {},
	"spawn_agent":    {},
	"delegate_agent": {},
	"run_agent":      {},
	"agent_runner":   {},
	"agent_swarm":    {},
}

var subagentKeywords = map[string]struct{}{
	"subagent":     {},
	"subagents":    {},
	"sub-agent":    {},
	"sub-agents":   {},
	"multi-agent":  {},
	"multiagent":   {},
	"agent-runner": {},
	"agent-swarm":  {},
	"orchestrator": {},
}

var subagentExports = map[string]struct{}{
	"runSubagent":          {},
	"spawnSubagent":        {},
	"createSubagentRunner": {},
	"SubagentRunner":       {},
	"AgentLoop":            {},
	"runAgentLoop":         {},
}

var agentLoopKeywords = map[string]struct{}{
	"agent-loop":     {},
	"agent_loop":     {},
	"compaction":     {},
	"model-router":   {},
	"model_router":   {},
	"llm-provider":   {},
	"provider":       {},
	"inference":      {},
	"session-loop":   {},
	"turn-loop":      {},
	"context-engine": {},
}

var agentLoopOnlyHooks = map[string]struct{}{
	"before_agent_start": {},
	"agent_start":        {},
	"agent_end":          {},
	"turn_start":         {},
	"turn_end":           {},
}

var tuiKeywords = map[string]struct{}{
	"tui":            {},
	"pi-tui":         {},
	"widget":         {},
	"widgets":        {},
	"statusline":     {},
	"status-line":    {},
	"status-bar":     {},
	"overlay":        {},
	"theme":          {},
	"terminal-ui":    {},
	"interactive-ui": {},
	"footer":         {},
	"dashboard-tui":  {},
}

var tuiManifestAPIs = map[string]struct{}{
	"registerTuiComponent":    {},
	"registerComponent":       {},
	"registerEntryRenderer":   {},
	"registerMessageRenderer": {},
	"registerTheme":           {},
	"registerWidget":          {},
	"registerPanel":           {},
	"registerCommandPalette":  {},
	"setEditorComponent":      {},
	"ui.custom":               {},
	"ui.editor":               {},
	"ui.select":               {},
	"ui.confirm":              {},
	"ui.input":                {},
}

// ClassifyExtension evaluates a discovered extension entry point (and its
// enclosing package.json, if present) under the narrowed Gemini Harness Pi
// policy: Skills + stateless Tool/Command packages load by default, while
// agent-loop, TUI, and subagent packages are auto-skipped by default.
func ClassifyExtension(ext DiscoveredExtension) PackageClassification {
	pkgDir, manifest, hasManifest := findEnclosingManifest(ext.Path)
	_ = pkgDir
	return classifyInputs(hasManifest, manifest, []string{ext.Path})
}

// ClassifyPackageDir evaluates a Pi package directory (its package.json and
// declared extension entrypoints) under the narrowed Gemini Harness Pi policy.
func ClassifyPackageDir(pkgDir string) PackageClassification {
	absDir, err := filepath.Abs(strings.TrimSpace(pkgDir))
	if err != nil {
		return PackageClassification{Category: CategorySupported}
	}
	manifest, hasManifest := readClassifyManifest(filepath.Join(absDir, "package.json"))
	var entryPaths []string
	if hasManifest {
		declared := append([]string(nil), manifest.Pi.Extensions...)
		if len(declared) == 0 {
			declared = append(declared, manifest.Extensions...)
		}
		for _, raw := range declared {
			resolved, err := resolvePackageEntries(absDir, raw)
			if err == nil {
				entryPaths = append(entryPaths, resolved...)
			}
		}
		if len(entryPaths) == 0 && strings.TrimSpace(manifest.Main) != "" {
			if p, err := resolvePackageEntry(absDir, manifest.Main); err == nil {
				entryPaths = append(entryPaths, p)
			}
		}
	}
	if len(entryPaths) == 0 {
		for _, candidate := range []string{"index.ts", "index.js", "index.mjs", "index.cjs"} {
			p := filepath.Join(absDir, candidate)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				entryPaths = append(entryPaths, p)
				break
			}
		}
	}
	return classifyInputs(hasManifest, manifest, entryPaths)
}

func classifyInputs(hasManifest bool, manifest *classifyManifest, entryPaths []string) PackageClassification {
	signalsByCat := map[PackageCategory][]string{}
	addSignal := func(cat PackageCategory, sig string) {
		for _, existing := range signalsByCat[cat] {
			if existing == sig {
				return
			}
		}
		signalsByCat[cat] = append(signalsByCat[cat], sig)
	}

	if hasManifest && manifest != nil {
		for _, kw := range manifest.Keywords {
			norm := strings.ToLower(strings.TrimSpace(kw))
			if norm == "" {
				continue
			}
			if _, ok := subagentKeywords[norm]; ok {
				addSignal(CategorySubagent, "manifest keyword "+norm)
			}
			if _, ok := agentLoopKeywords[norm]; ok {
				addSignal(CategoryAgentLoop, "manifest keyword "+norm)
			}
			if _, ok := tuiKeywords[norm]; ok {
				addSignal(CategoryTUI, "manifest keyword "+norm)
			}
		}
		for _, tok := range manifestTokens(manifest.Name) {
			if tok == "subagent" || tok == "subagents" {
				addSignal(CategorySubagent, "manifest name token "+tok)
			}
			if tok == "tui" || tok == "statusline" {
				addSignal(CategoryTUI, "manifest name token "+tok)
			}
		}
		descLower := strings.ToLower(manifest.Description)
		for _, phrase := range []string{"subagent", "sub-agent", "multi-agent", "agent loop", "agent-loop"} {
			if strings.Contains(descLower, phrase) {
				if strings.Contains(phrase, "loop") {
					addSignal(CategoryAgentLoop, "manifest description mentions "+phrase)
				} else {
					addSignal(CategorySubagent, "manifest description mentions "+phrase)
				}
			}
		}
		for _, tool := range manifest.Pi.Tools {
			norm := strings.ToLower(strings.TrimSpace(tool))
			if _, ok := subagentToolNames[norm]; ok {
				addSignal(CategorySubagent, "manifest pi.tools declares "+strings.TrimSpace(tool))
			}
		}
		for _, hook := range manifest.Pi.Hooks {
			h := strings.TrimSpace(hook)
			if _, ok := Tier3Hooks[h]; ok {
				addSignal(CategoryAgentLoop, "manifest pi.hooks declares "+h)
			}
			if _, ok := agentLoopOnlyHooks[h]; ok {
				addSignal(CategoryAgentLoop, "manifest pi.hooks declares "+h)
			}
		}
		for _, apiName := range manifest.Pi.APIs {
			a := strings.TrimSpace(apiName)
			if a == "registerProvider" || a == "registerModel" {
				addSignal(CategoryAgentLoop, "manifest pi.apis declares "+a)
			}
			if _, ok := tuiManifestAPIs[a]; ok {
				addSignal(CategoryTUI, "manifest pi.apis declares "+a)
			}
		}
	}

	for _, entryPath := range entryPaths {
		if strings.TrimSpace(entryPath) == "" {
			continue
		}
		raw, err := readBoundedFile(entryPath, maxCompatSourceBytes)
		if err != nil {
			continue
		}
		src := string(raw)

		// 1. Subagent registered tool names & exports (always checked, package or standalone).
		for _, re := range []*regexp.Regexp{reRegisterToolName, reDefineToolName} {
			for _, m := range re.FindAllStringSubmatch(src, -1) {
				toolName := strings.TrimSpace(m[1])
				if _, ok := subagentToolNames[strings.ToLower(toolName)]; ok {
					addSignal(CategorySubagent, "registers subagent tool "+toolName)
				}
			}
		}
		for _, m := range reExportSymbol.FindAllStringSubmatch(src, -1) {
			sym := strings.TrimSpace(m[1])
			if _, ok := subagentExports[sym]; ok {
				addSignal(CategorySubagent, "exports "+sym)
			}
		}

		// 2. Agent-loop hooks & APIs.
		for _, m := range reHookCall.FindAllStringSubmatch(src, -1) {
			hook := strings.TrimSpace(m[1])
			if _, ok := agentLoopOnlyHooks[hook]; ok {
				addSignal(CategoryAgentLoop, "registers agent-loop hook "+hook)
			} else if hasManifest {
				if _, ok := Tier3Hooks[hook]; ok {
					addSignal(CategoryAgentLoop, "registers Tier-3 agent-loop hook "+hook)
				}
			}
		}
		for _, m := range reAgentLoopCall.FindAllString(src, -1) {
			addSignal(CategoryAgentLoop, "calls "+strings.TrimSuffix(strings.TrimSpace(m), "("))
		}

		// 3. TUI widget / loop / renderer APIs.
		tuiRe := reStrictTUICall
		if hasManifest {
			tuiRe = rePkgTUICall
		}
		for _, m := range tuiRe.FindAllString(src, -1) {
			addSignal(CategoryTUI, "calls "+strings.TrimSuffix(strings.TrimSpace(m), "("))
		}
	}

	// Deterministic priority: subagent > agent_loop > tui.
	for _, cat := range []PackageCategory{CategorySubagent, CategoryAgentLoop, CategoryTUI} {
		sigs := signalsByCat[cat]
		if len(sigs) == 0 {
			continue
		}
		sort.Strings(sigs)
		return PackageClassification{
			Category: cat,
			AutoSkip: true,
			Reason: fmt.Sprintf(
				"auto-skipped (%s): Gemini Harness supports Skills and stateless Tool/Command Pi packages by default (detected: %s)",
				cat,
				strings.Join(sigs, ", "),
			),
			Signals: sigs,
		}
	}

	return PackageClassification{
		Category: CategorySupported,
		AutoSkip: false,
	}
}

func findEnclosingManifest(entryPath string) (string, *classifyManifest, bool) {
	if strings.TrimSpace(entryPath) == "" {
		return "", nil, false
	}
	dir := filepath.Dir(entryPath)
	for depth := 0; depth < 4; depth++ {
		manifestPath := filepath.Join(dir, "package.json")
		if m, ok := readClassifyManifest(manifestPath); ok {
			return dir, m, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", nil, false
}

func readClassifyManifest(path string) (*classifyManifest, bool) {
	raw, err := readBoundedFile(path, maxCompatSourceBytes)
	if err != nil {
		return nil, false
	}
	var m classifyManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, false
	}
	return &m, true
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() > maxBytes {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("skipped %s", path)
	}
	return os.ReadFile(path)
}

func manifestTokens(s string) []string {
	parts := reNonWordToken.Split(strings.ToLower(s), -1)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

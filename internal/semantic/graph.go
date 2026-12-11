package semantic

import (
	"path"
	"slices"
	"strings"
)

type goModuleInfo struct {
	Root string // repo-relative normalized directory ("." or "subdir/...")
	Path string // module path from go.mod (no trailing slash)
}

type graphIndex struct {
	fileForward map[string][]string
	fileReverse map[string][]string
	pkgForward  map[string][]string
	pkgReverse  map[string][]string
	pkgFiles    map[string][]string
	modules     []goModuleInfo
	moduleByDir map[string]goModuleInfo
}

func buildGraphIndex(files map[string]*FileNode, modules map[string]string) *graphIndex {
	g := &graphIndex{
		fileForward: make(map[string][]string, len(files)),
		fileReverse: make(map[string][]string, len(files)),
		pkgForward:  make(map[string][]string),
		pkgReverse:  make(map[string][]string),
		pkgFiles:    make(map[string][]string),
		moduleByDir: make(map[string]goModuleInfo, len(modules)),
	}

	for rawRoot, rawMod := range modules {
		modPath := strings.TrimSuffix(strings.TrimSpace(rawMod), "/")
		if modPath == "" {
			continue
		}
		modRoot := normalizeDir(rawRoot)
		info := goModuleInfo{Root: modRoot, Path: modPath}
		g.moduleByDir[modRoot] = info
		g.modules = append(g.modules, info)
	}
	// Longest module path first so nested modules match before parent modules.
	slices.SortFunc(g.modules, func(a, b goModuleInfo) int {
		if len(a.Path) != len(b.Path) {
			return len(b.Path) - len(a.Path)
		}
		return strings.Compare(a.Root, b.Root)
	})

	// Group Go files by repo-relative package directory.
	goPkgSet := make(map[string]bool)
	for relPath, node := range files {
		if node.Language == LangGo {
			dir := normalizeDir(path.Dir(relPath))
			goPkgSet[dir] = true
			g.pkgFiles[dir] = append(g.pkgFiles[dir], relPath)
		}
	}
	for dir := range g.pkgFiles {
		slices.Sort(g.pkgFiles[dir])
	}

	fileFwdSets := make(map[string]map[string]bool, len(files))
	fileRevSets := make(map[string]map[string]bool, len(files))
	pkgFwdSets := make(map[string]map[string]bool, len(goPkgSet))
	pkgRevSets := make(map[string]map[string]bool, len(goPkgSet))

	addEdge := func(m map[string]map[string]bool, from, to string) {
		if from == "" || to == "" || from == to {
			return
		}
		if m[from] == nil {
			m[from] = make(map[string]bool)
		}
		m[from][to] = true
	}

	for relPath, node := range files {
		switch node.Language {
		case LangGo:
			srcPkg := normalizeDir(path.Dir(relPath))
			srcMod := g.moduleForDir(srcPkg)
			for _, imp := range node.Imports {
				target := resolveGoImport(imp, srcMod, g.modules, goPkgSet)
				addEdge(fileFwdSets, relPath, target)
				addEdge(pkgFwdSets, srcPkg, target)
				if goPkgSet[target] {
					addEdge(pkgRevSets, target, srcPkg)
					for _, targetFile := range g.pkgFiles[target] {
						if targetFile != relPath {
							addEdge(fileRevSets, targetFile, relPath)
						}
					}
				} else {
					addEdge(pkgRevSets, target, srcPkg)
				}
			}
		case LangTypeScript, LangJavaScript:
			for _, imp := range node.Imports {
				target, isLocal := resolveScriptImport(relPath, imp, files)
				addEdge(fileFwdSets, relPath, target)
				if isLocal {
					addEdge(fileRevSets, target, relPath)
				}
			}
		case LangPython:
			for _, imp := range node.Imports {
				target, isLocal := resolvePythonImport(relPath, imp, files)
				addEdge(fileFwdSets, relPath, target)
				if isLocal {
					addEdge(fileRevSets, target, relPath)
				}
			}
		case LangRust:
			for _, imp := range node.Imports {
				target, isLocal := resolveRustImport(relPath, imp, files)
				addEdge(fileFwdSets, relPath, target)
				if isLocal {
					addEdge(fileRevSets, target, relPath)
				}
			}
		}
	}

	g.fileForward = freezeSetMap(fileFwdSets)
	g.fileReverse = freezeSetMap(fileRevSets)
	g.pkgForward = freezeSetMap(pkgFwdSets)
	g.pkgReverse = freezeSetMap(pkgRevSets)
	return g
}

func (g *graphIndex) moduleForDir(dir string) goModuleInfo {
	cur := normalizeDir(dir)
	for {
		if mod, ok := g.moduleByDir[cur]; ok {
			return mod
		}
		if cur == "." || cur == "/" || cur == "" {
			return goModuleInfo{}
		}
		parent := normalizeDir(path.Dir(cur))
		if parent == cur {
			return goModuleInfo{}
		}
		cur = parent
	}
}

func (g *graphIndex) dependencies(fileOrPkg string, files map[string]*FileNode) ([]string, []string) {
	key := normalizeRelPath(fileOrPkg)
	if key == "" {
		return nil, nil
	}
	// Resolve full Go import path against any discovered module in the workspace.
	for _, mod := range g.modules {
		if key == mod.Path {
			key = mod.Root
			break
		}
		if strings.HasPrefix(key, mod.Path+"/") {
			suffix := strings.TrimPrefix(key, mod.Path+"/")
			key = joinModRel(mod.Root, suffix)
			break
		}
	}

	if _, isFile := files[key]; isFile {
		return slices.Clone(g.fileForward[key]), slices.Clone(g.fileReverse[key])
	}
	if _, isPkg := g.pkgFiles[key]; isPkg || len(g.pkgForward[key]) > 0 || len(g.pkgReverse[key]) > 0 {
		return slices.Clone(g.pkgForward[key]), slices.Clone(g.pkgReverse[key])
	}
	return slices.Clone(g.fileForward[key]), slices.Clone(g.fileReverse[key])
}

func (g *graphIndex) affectedFiles(changedPaths []string, files map[string]*FileNode) AffectedResult {
	changedSet := make(map[string]bool, len(changedPaths))
	changedList := make([]string, 0, len(changedPaths))
	for _, raw := range changedPaths {
		p := normalizeRelPath(raw)
		if p == "" || changedSet[p] {
			continue
		}
		changedSet[p] = true
		changedList = append(changedList, p)
	}
	slices.Sort(changedList)

	// Seed queue with changed files; if a changed path is a Go package dir, include its files.
	seedFiles := make([]string, 0, len(changedList))
	seedSet := make(map[string]bool, len(changedList))
	for _, p := range changedList {
		if pkgFiles, ok := g.pkgFiles[p]; ok {
			for _, f := range pkgFiles {
				if !seedSet[f] {
					seedSet[f] = true
					seedFiles = append(seedFiles, f)
				}
			}
			continue
		}
		if !seedSet[p] {
			seedSet[p] = true
			seedFiles = append(seedFiles, p)
		}
	}

	directSet := make(map[string]bool)
	visited := make(map[string]bool, len(seedFiles))
	queue := make([]string, 0, len(seedFiles))
	for _, f := range seedFiles {
		visited[f] = true
		queue = append(queue, f)
		for _, dep := range g.fileReverse[f] {
			if !seedSet[dep] {
				directSet[dep] = true
			}
		}
	}

	transitiveSet := make(map[string]bool)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, dep := range g.fileReverse[cur] {
			if visited[dep] {
				continue
			}
			visited[dep] = true
			transitiveSet[dep] = true
			queue = append(queue, dep)
		}
	}

	direct := sortedKeys(directSet)
	transitive := sortedKeys(transitiveSet)

	allSet := make(map[string]bool, len(seedFiles)+len(transitive))
	for _, f := range seedFiles {
		allSet[f] = true
	}
	for _, f := range transitive {
		allSet[f] = true
	}
	allAffected := sortedKeys(allSet)

	pkgSet := make(map[string]bool)
	for _, f := range allAffected {
		if node, ok := files[f]; ok && node.Language == LangGo {
			pkgSet[normalizeDir(path.Dir(f))] = true
		} else if _, ok := g.pkgFiles[f]; ok {
			pkgSet[f] = true
		}
	}

	return AffectedResult{
		Changed:              changedList,
		DirectDependents:     direct,
		TransitiveDependents: transitive,
		AffectedFiles:        allAffected,
		AffectedPackages:     sortedKeys(pkgSet),
	}
}

func (g *graphIndex) snapshot() DependencyGraph {
	fwd := make(map[string][]string, len(g.fileForward))
	for k, v := range g.fileForward {
		fwd[k] = slices.Clone(v)
	}
	rev := make(map[string][]string, len(g.fileReverse))
	for k, v := range g.fileReverse {
		rev[k] = slices.Clone(v)
	}
	return DependencyGraph{
		Forward: fwd,
		Reverse: rev,
	}
}

func joinModRel(modRoot, suffix string) string {
	suffix = strings.TrimPrefix(suffix, "/")
	if modRoot == "" || modRoot == "." {
		if suffix == "" {
			return "."
		}
		return normalizeDir(suffix)
	}
	if suffix == "" {
		return modRoot
	}
	return normalizeDir(path.Join(modRoot, suffix))
}

func matchModuleImport(imp string, mod goModuleInfo, goPkgSet map[string]bool) (string, bool) {
	if mod.Path == "" {
		return "", false
	}
	if imp == mod.Path {
		if goPkgSet[mod.Root] {
			return mod.Root, true
		}
		return "", false
	}
	if strings.HasPrefix(imp, mod.Path+"/") {
		cand := joinModRel(mod.Root, strings.TrimPrefix(imp, mod.Path+"/"))
		if goPkgSet[cand] {
			return cand, true
		}
	}
	return "", false
}

func resolveGoImport(imp string, srcMod goModuleInfo, allMods []goModuleInfo, goPkgSet map[string]bool) string {
	if cand, ok := matchModuleImport(imp, srcMod, goPkgSet); ok {
		return cand
	}
	for _, mod := range allMods {
		if mod.Root == srcMod.Root && mod.Path == srcMod.Path {
			continue
		}
		if cand, ok := matchModuleImport(imp, mod, goPkgSet); ok {
			return cand
		}
	}
	return imp
}

var scriptExtensions = []string{
	".ts", ".tsx", ".mts", ".cts",
	".js", ".jsx", ".mjs", ".cjs",
}

func resolveScriptImport(srcFile, imp string, files map[string]*FileNode) (string, bool) {
	if !strings.HasPrefix(imp, ".") {
		return imp, false
	}
	base := normalizeRelPath(path.Join(path.Dir(srcFile), imp))
	if _, ok := files[base]; ok {
		return base, true
	}
	for _, ext := range scriptExtensions {
		cand := base + ext
		if _, ok := files[cand]; ok {
			return cand, true
		}
	}
	for _, ext := range scriptExtensions {
		cand := path.Join(base, "index"+ext)
		if _, ok := files[cand]; ok {
			return cand, true
		}
	}
	// TypeScript ESM imports often use .js/.jsx suffix for .ts/.tsx source files.
	if strings.HasSuffix(base, ".js") || strings.HasSuffix(base, ".jsx") {
		stem := strings.TrimSuffix(strings.TrimSuffix(base, ".jsx"), ".js")
		for _, ext := range []string{".ts", ".tsx"} {
			cand := stem + ext
			if _, ok := files[cand]; ok {
				return cand, true
			}
		}
	}
	return base, false
}

func resolvePythonImport(srcFile, imp string, files map[string]*FileNode) (string, bool) {
	if strings.HasPrefix(imp, ".") {
		dots := 0
		for dots < len(imp) && imp[dots] == '.' {
			dots++
		}
		rest := imp[dots:]
		dir := path.Dir(srcFile)
		for i := 1; i < dots; i++ {
			dir = path.Dir(dir)
		}
		var base string
		if rest == "" {
			base = normalizeRelPath(dir)
		} else {
			base = normalizeRelPath(path.Join(dir, strings.ReplaceAll(rest, ".", "/")))
		}
		if cand := matchPythonFile(base, files); cand != "" {
			return cand, true
		}
		return imp, false
	}

	base := normalizeRelPath(strings.ReplaceAll(imp, ".", "/"))
	if cand := matchPythonFile(base, files); cand != "" {
		return cand, true
	}
	return imp, false
}

func matchPythonFile(base string, files map[string]*FileNode) string {
	if base == "" || base == "." {
		if _, ok := files["__init__.py"]; ok {
			return "__init__.py"
		}
		return ""
	}
	if cand := base + ".py"; files[cand] != nil {
		return cand
	}
	if cand := path.Join(base, "__init__.py"); files[cand] != nil {
		return cand
	}
	return ""
}

func resolveRustImport(srcFile, imp string, files map[string]*FileNode) (string, bool) {
	srcDir := path.Dir(srcFile)
	if strings.HasPrefix(imp, "mod::") {
		modName := strings.TrimPrefix(imp, "mod::")
		if cand := matchRustModule(srcDir, []string{modName}, files); cand != "" {
			return cand, true
		}
		stem := strings.TrimSuffix(path.Base(srcFile), ".rs")
		if stem != "lib" && stem != "main" && stem != "mod" {
			if cand := matchRustModule(path.Join(srcDir, stem), []string{modName}, files); cand != "" {
				return cand, true
			}
		}
		return imp, false
	}

	parts := strings.Split(imp, "::")
	if len(parts) < 2 {
		return imp, false
	}
	var baseDir string
	var segs []string
	switch parts[0] {
	case "crate":
		baseDir = rustCrateSrcRoot(srcFile)
		segs = parts[1:]
	case "self":
		baseDir = srcDir
		segs = parts[1:]
	case "super":
		baseDir = srcDir
		idx := 0
		for idx < len(parts) && parts[idx] == "super" {
			baseDir = path.Dir(baseDir)
			idx++
		}
		segs = parts[idx:]
	default:
		return imp, false
	}
	if len(segs) == 0 {
		return imp, false
	}
	// Try full path first, then progressively strip trailing symbol names (e.g. crate::foo::MyStruct -> foo.rs).
	for n := len(segs); n >= 1; n-- {
		if cand := matchRustModule(baseDir, segs[:n], files); cand != "" {
			return cand, true
		}
	}
	return imp, false
}

func rustCrateSrcRoot(srcFile string) string {
	dir := normalizeDir(path.Dir(srcFile))
	for {
		if path.Base(dir) == "src" {
			return dir
		}
		if dir == "." || dir == "/" || dir == "" {
			return "."
		}
		parent := normalizeDir(path.Dir(dir))
		if parent == dir {
			return "."
		}
		dir = parent
	}
}

func matchRustModule(baseDir string, segs []string, files map[string]*FileNode) string {
	joined := normalizeRelPath(path.Join(append([]string{baseDir}, segs...)...))
	if joined == "" || joined == "." {
		return ""
	}
	if cand := joined + ".rs"; files[cand] != nil {
		return cand
	}
	if cand := path.Join(joined, "mod.rs"); files[cand] != nil {
		return cand
	}
	return ""
}

func freezeSetMap(src map[string]map[string]bool) map[string][]string {
	out := make(map[string][]string, len(src))
	for k, set := range src {
		out[k] = sortedKeys(set)
	}
	return out
}

func sortedKeys(set map[string]bool) []string {
	if len(set) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func normalizeDir(dir string) string {
	cleaned := path.Clean(strings.ReplaceAll(dir, "\\", "/"))
	if cleaned == "" {
		return "."
	}
	return cleaned
}

func normalizeRelPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	cleaned := path.Clean(strings.ReplaceAll(trimmed, "\\", "/"))
	cleaned = strings.TrimPrefix(cleaned, "./")
	return cleaned
}

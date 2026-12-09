package semantic

import (
	"path"
	"slices"
	"strings"
)

type graphIndex struct {
	fileForward map[string][]string
	fileReverse map[string][]string
	pkgForward  map[string][]string
	pkgReverse  map[string][]string
	pkgFiles    map[string][]string
	modulePath  string
}

func buildGraphIndex(files map[string]*FileNode, modulePath string) *graphIndex {
	g := &graphIndex{
		fileForward: make(map[string][]string, len(files)),
		fileReverse: make(map[string][]string, len(files)),
		pkgForward:  make(map[string][]string),
		pkgReverse:  make(map[string][]string),
		pkgFiles:    make(map[string][]string),
		modulePath:  strings.TrimSuffix(strings.TrimSpace(modulePath), "/"),
	}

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
			for _, imp := range node.Imports {
				target := resolveGoImport(imp, g.modulePath, goPkgSet)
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
		}
	}

	g.fileForward = freezeSetMap(fileFwdSets)
	g.fileReverse = freezeSetMap(fileRevSets)
	g.pkgForward = freezeSetMap(pkgFwdSets)
	g.pkgReverse = freezeSetMap(pkgRevSets)
	return g
}

func (g *graphIndex) dependencies(fileOrPkg string, files map[string]*FileNode) ([]string, []string) {
	key := normalizeRelPath(fileOrPkg)
	if key == "" {
		return nil, nil
	}
	// Strip module path prefix if caller passed full Go import path.
	if g.modulePath != "" {
		if key == g.modulePath {
			key = "."
		} else if strings.HasPrefix(key, g.modulePath+"/") {
			key = strings.TrimPrefix(key, g.modulePath+"/")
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

func resolveGoImport(imp, modulePath string, goPkgSet map[string]bool) string {
	if modulePath == "" {
		return imp
	}
	if imp == modulePath && goPkgSet["."] {
		return "."
	}
	if strings.HasPrefix(imp, modulePath+"/") {
		rel := strings.TrimPrefix(imp, modulePath+"/")
		if goPkgSet[rel] {
			return rel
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

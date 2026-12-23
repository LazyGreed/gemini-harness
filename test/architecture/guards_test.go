package architecture_test

import (
	"bufio"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

const (
	modulePath         = "github.com/LazyGreed/gemini-harness"
	allowedCmdInternal = modulePath + "/internal/cli"
	maxDirectDeps      = 2
)

var allowedDirectDeps = map[string]bool{
	"github.com/BurntSushi/toml": true,
	"golang.org/x/sys":           true,
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate repository root (go.mod) from %s", dir)
		}
		dir = parent
	}
}

func hasDigit(s string) bool {
	for _, r := range s {
		if unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func TestNoDigitsInFilenames(t *testing.T) {
	root := repoRoot(t)
	var violations []string
	for _, sub := range []string{"cmd", "internal", "test", "docs"} {
		base := filepath.Join(root, sub)
		err := filepath.WalkDir(base, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				// Skip transient dot-prefixed temp dirs (e.g. test/release/.release-test-*).
				if strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			slashRel := filepath.ToSlash(rel)
			if strings.HasPrefix(slashRel, "docs/rfcs/RFC-") {
				return nil
			}
			if hasDigit(d.Name()) {
				violations = append(violations, slashRel)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", sub, err)
		}
	}
	if len(violations) > 0 {
		t.Fatalf("filenames must not contain digits (AGENTS.md naming rule): %v", violations)
	}
}

func TestNoColocatedGoTests(t *testing.T) {
	root := repoRoot(t)
	var violations []string
	for _, sub := range []string{"cmd", "internal"} {
		base := filepath.Join(root, sub)
		err := filepath.WalkDir(base, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				// Skip transient dot-prefixed temp dirs (e.g. test/release/.release-test-*).
				if strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(d.Name(), "_test.go") {
				rel, err := filepath.Rel(root, path)
				if err != nil {
					return err
				}
				violations = append(violations, filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", sub, err)
		}
	}
	if len(violations) > 0 {
		t.Fatalf("colocated *_test.go files must live under test/<pkg>/: %v", violations)
	}
}

func TestCmdCompositionRootImportsOnlyCLI(t *testing.T) {
	root := repoRoot(t)
	cmdDir := filepath.Join(root, "cmd", "gemini-harness")
	fset := token.NewFileSet()
	internalPrefix := modulePath + "/internal/"
	var violations []string

	err := filepath.WalkDir(cmdDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		for _, imp := range file.Imports {
			importPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			if strings.HasPrefix(importPath, internalPrefix) && importPath != allowedCmdInternal {
				violations = append(violations, filepath.ToSlash(rel)+" -> "+importPath)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("inspect cmd/gemini-harness: %v", err)
	}
	if len(violations) > 0 {
		t.Fatalf("cmd/gemini-harness must import only %s from internal/: %v", allowedCmdInternal, violations)
	}
}

func TestGoModDirectDependencyCeiling(t *testing.T) {
	root := repoRoot(t)
	f, err := os.Open(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("open go.mod: %v", err)
	}
	defer f.Close()

	var direct []string
	inRequireBlock := false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if idx := strings.Index(line, "//"); idx >= 0 {
			comment := strings.TrimSpace(line[idx+2:])
			if strings.Contains(comment, "indirect") {
				continue
			}
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		if line == "require (" {
			inRequireBlock = true
			continue
		}
		if inRequireBlock && line == ")" {
			inRequireBlock = false
			continue
		}
		if strings.HasPrefix(line, "require ") && !strings.HasSuffix(line, "(") {
			fields := strings.Fields(strings.TrimPrefix(line, "require "))
			if len(fields) >= 2 {
				direct = append(direct, fields[0])
			}
			continue
		}
		if inRequireBlock {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				direct = append(direct, fields[0])
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan go.mod: %v", err)
	}
	if len(direct) > maxDirectDeps {
		t.Fatalf("go.mod has %d direct dependencies (ceiling %d, RFC-0006): %v", len(direct), maxDirectDeps, direct)
	}
	for _, dep := range direct {
		if !allowedDirectDeps[dep] {
			t.Fatalf("unexpected direct dependency %q in go.mod (allowed: BurntSushi/toml, golang.org/x/sys)", dep)
		}
	}
}

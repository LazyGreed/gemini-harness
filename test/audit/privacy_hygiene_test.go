package audit_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestRepoPrivacyAndNoFingerprinting(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	forbidden := []*regexp.Regexp{
		regexp.MustCompile(`(?i)board\.kosal\.dev`),
		regexp.MustCompile(`(?i)kosal\.dev`),
		regexp.MustCompile(`(?i)/home/(k|dev)/`),
		regexp.MustCompile(`/etc/machine-id`),
		regexp.MustCompile(`/sys/class/dmi`),
		regexp.MustCompile(`HardwareAddr`),
		regexp.MustCompile(`(?i)localmcp`),
		regexp.MustCompile(`(?i)ssesweb`),
	}

	skipDirs := map[string]bool{
		".git":         true,
		".harness":     true,
		"node_modules": true,
		"vendor":       true,
	}

	err = filepath.WalkDir(repoRoot, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}
		if rel == filepath.Join("test", "audit", "privacy_hygiene_test.go") {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(rel))
		switch ext {
		case ".go", ".md", ".txt", ".toml", ".yml", ".yaml", ".json", ".js", ".css", ".html", ".sh":
		default:
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		content := string(data)
		for _, rx := range forbidden {
			if loc := rx.FindStringIndex(content); loc != nil {
				t.Errorf("forbidden privacy/fingerprinting pattern %q found in %s", rx.String(), rel)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
}

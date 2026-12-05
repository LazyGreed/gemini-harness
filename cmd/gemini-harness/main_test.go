package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestRunDispatchesOpsCommandWithFlags(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{"install", []string{"install", "--package", "/tmp/package", "--sha256", "bad"}, "--sha256 must be"},
		{"start", []string{"start", "--local-only", "--tunnel"}, "mutually exclusive"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code, err := run(context.Background(), test.args, &stdout, &stderr)
			if code != 2 {
				t.Fatalf("run(%q) = %d, want 2 (stderr %q, error %v)", test.args, code, stderr.String(), err)
			}
			observed := stderr.String()
			if err != nil {
				observed += err.Error()
			}
			if strings.Contains(observed, "flag provided but not defined") {
				t.Fatalf("command flags were parsed by the global set: %s", observed)
			}
			if !strings.Contains(observed, test.want) {
				t.Fatalf("command did not reach ops validation: want %q in %q", test.want, observed)
			}
		})
	}
}

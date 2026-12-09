package workflow_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

func TestListArgNativeAndCSV(t *testing.T) {
	for _, test := range []struct {
		name string
		arg  map[string]any
		want []string
	}{
		{"native array", map[string]any{"write_globs": []any{"a,b", "c"}}, []string{"a,b", "c"}},
		{"csv alias", map[string]any{"write_globs_csv": "one.txt, two.txt"}, []string{"one.txt", "two.txt"}},
		{"native string list", map[string]any{"depends": []string{"one", "two"}}, []string{"one", "two"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			key := "write_globs"
			if test.arg["depends"] != nil {
				key = "depends"
			}
			got, err := workflow.ParseListArg(test.arg, key)
			if err != nil || !slices.Equal(got, test.want) {
				t.Fatalf("got %v, %v; want %v", got, err, test.want)
			}
		})
	}
	for name, test := range map[string]struct {
		arg  map[string]any
		want string
	}{
		"both forms":      {map[string]any{"depends": []any{"one"}, "depends_csv": "one"}, "supply only one"},
		"wrong CSV type":  {map[string]any{"depends_csv": 3}, "must be a string"},
		"wrong item":      {map[string]any{"depends": []any{3}}, "must contain only strings"},
		"empty item":      {map[string]any{"depends": []any{" "}}, "invalid item"},
		"too many":        {map[string]any{"depends_csv": strings.Repeat("x,", workflow.MaxStreams) + "x"}, "too many entries"},
		"native not list": {map[string]any{"depends": "one"}, "must be an array of strings"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := workflow.ParseListArg(test.arg, "depends")
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got %v, want %q", err, test.want)
			}
		})
	}
}

func TestGUIEvidenceIDsNativeAndCSV(t *testing.T) {
	for _, test := range []struct {
		arg  map[string]any
		want []string
	}{
		{map[string]any{"gui_evidence_ids": []any{"b", "a", "b"}}, []string{"b", "a"}},
		{map[string]any{"gui_evidence_ids_csv": " b, a ,b "}, []string{"b", "a"}},
		{nil, nil},
	} {
		got, err := workflow.ParseGUIEvidenceIDs(test.arg)
		if err != nil || !reflect.DeepEqual(got, test.want) {
			t.Fatalf("got %v, %v; want %v", got, err, test.want)
		}
	}
	for name, test := range map[string]struct {
		arg  map[string]any
		want string
	}{
		"both forms":    {map[string]any{"gui_evidence_ids": []any{"a"}, "gui_evidence_ids_csv": "a"}, "supply only one"},
		"invalid ID":    {map[string]any{"gui_evidence_ids": []any{"bad id"}}, "invalid ID"},
		"invalid alias": {map[string]any{"gui_evidence_ids_csv": "bad id"}, "invalid ID in gui_evidence_ids_csv"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := workflow.ParseGUIEvidenceIDs(test.arg)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got %v, want %q", err, test.want)
			}
		})
	}
}

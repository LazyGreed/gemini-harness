package workflow

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestListArgNativeAndCSV(t *testing.T) {
	for _, test := range []struct {
		name string
		arg  record
		want []string
	}{
		{"native array", record{"write_globs": []any{"a,b", "c"}}, []string{"a,b", "c"}},
		{"csv alias", record{"write_globs_csv": "one.txt, two.txt"}, []string{"one.txt", "two.txt"}},
		{"native string list", record{"depends": []string{"one", "two"}}, []string{"one", "two"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := listArg(test.arg, "write_globs")
			if test.arg["depends"] != nil {
				got, err = listArg(test.arg, "depends")
			}
			if err != nil || !slices.Equal(got, test.want) {
				t.Fatalf("got %v, %v; want %v", got, err, test.want)
			}
		})
	}
	for name, test := range map[string]struct {
		arg  record
		want string
	}{
		"both forms":      {record{"depends": []any{"one"}, "depends_csv": "one"}, "supply only one"},
		"wrong CSV type":  {record{"depends_csv": 3}, "must be a string"},
		"wrong item":      {record{"depends": []any{3}}, "must contain strings"},
		"empty item":      {record{"depends": []any{" "}}, "invalid item"},
		"too many":        {record{"depends_csv": strings.Repeat("x,", maxStreams) + "x"}, "too many entries"},
		"native not list": {record{"depends": "one"}, "must be a list"},
	} {
		t.Run(name, func(t *testing.T) {
			key := "depends"
			if _, ok := test.arg["depends_csv"]; ok {
				key = "depends"
			}
			_, err := listArg(test.arg, key)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got %v, want %q", err, test.want)
			}
		})
	}
}

func TestGUIEvidenceIDsNativeAndCSV(t *testing.T) {
	for _, test := range []struct {
		arg  record
		want []string
	}{
		{record{"gui_evidence_ids": []any{"b", "a", "b"}}, []string{"b", "a"}},
		{record{"gui_evidence_ids_csv": " b, a ,b "}, []string{"b", "a"}},
		{nil, nil},
	} {
		got, err := guiEvidenceIDs(test.arg)
		if err != nil || !reflect.DeepEqual(got, test.want) {
			t.Fatalf("got %v, %v; want %v", got, err, test.want)
		}
	}
	for name, test := range map[string]struct {
		arg  record
		want string
	}{
		"both forms":    {record{"gui_evidence_ids": []any{"a"}, "gui_evidence_ids_csv": "a"}, "supply only one"},
		"invalid ID":    {record{"gui_evidence_ids": []any{"bad id"}}, "invalid ID"},
		"invalid alias": {record{"gui_evidence_ids_csv": "bad id"}, "invalid ID in gui_evidence_ids_csv"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := guiEvidenceIDs(test.arg)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got %v, want %q", err, test.want)
			}
		})
	}
}

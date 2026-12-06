package workflow

import (
	"strings"
	"testing"
)

func TestQuintetV2AdaptivePathsAndEmbeddedContract(t *testing.T) {
	if !strings.Contains(QuintetV2Workflow, "single_stream_fast") || !strings.Contains(QuintetV2Workflow, "promoted_dag") {
		t.Fatalf("embedded QuintetV2Workflow missing adaptive path docs")
	}

	single := &task{Streams: map[string]*stream{
		"s1": {ID: "s1"},
	}}
	if got := adaptivePath(single, []string{"s1"}); got != "single_stream_fast" {
		t.Fatalf("expected single_stream_fast, got %q", got)
	}

	parallel := &task{Streams: map[string]*stream{
		"s1": {ID: "s1"},
		"s2": {ID: "s2"},
	}}
	if got := adaptivePath(parallel, []string{"s1", "s2"}); got != "independent_parallel" {
		t.Fatalf("expected independent_parallel, got %q", got)
	}

	dag := &task{Streams: map[string]*stream{
		"s1": {ID: "s1"},
		"s2": {ID: "s2", Depends: []string{"s1"}},
	}}
	if got := adaptivePath(dag, []string{"s1", "s2"}); got != "promoted_dag" {
		t.Fatalf("expected promoted_dag, got %q", got)
	}

	readDag := &task{Streams: map[string]*stream{
		"s1": {ID: "s1"},
		"s2": {ID: "s2", ReadDepends: []string{"s1"}},
	}}
	if got := adaptivePath(readDag, []string{"s1", "s2"}); got != "promoted_dag" {
		t.Fatalf("expected promoted_dag for read_depends, got %q", got)
	}
}

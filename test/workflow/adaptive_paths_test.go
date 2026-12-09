package workflow_test

import (
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/workflow"
)

func TestAdaptivePathsAndEmbeddedContract(t *testing.T) {
	if !strings.Contains(workflow.AdaptiveWorkflowContract, "single_stream_fast") || !strings.Contains(workflow.AdaptiveWorkflowContract, "promoted_dag") {
		t.Fatalf("embedded AdaptiveWorkflowContract missing adaptive path docs")
	}
	if workflow.QuintetV2Workflow != workflow.AdaptiveWorkflowContract {
		t.Fatalf("compatibility alias QuintetV2Workflow diverged from AdaptiveWorkflowContract")
	}

	single := &workflow.Task{Streams: map[string]*workflow.Stream{
		"s1": {ID: "s1"},
	}}
	if got := workflow.ComputeAdaptivePath(single, []string{"s1"}); got != workflow.AdaptivePathSingleStreamFast {
		t.Fatalf("expected %q, got %q", workflow.AdaptivePathSingleStreamFast, got)
	}

	parallel := &workflow.Task{Streams: map[string]*workflow.Stream{
		"s1": {ID: "s1"},
		"s2": {ID: "s2"},
	}}
	if got := workflow.ComputeAdaptivePath(parallel, []string{"s1", "s2"}); got != workflow.AdaptivePathIndependentParallel {
		t.Fatalf("expected %q, got %q", workflow.AdaptivePathIndependentParallel, got)
	}

	dag := &workflow.Task{Streams: map[string]*workflow.Stream{
		"s1": {ID: "s1"},
		"s2": {ID: "s2", Depends: []string{"s1"}},
	}}
	if got := workflow.ComputeAdaptivePath(dag, []string{"s1", "s2"}); got != workflow.AdaptivePathPromotedDAG {
		t.Fatalf("expected %q, got %q", workflow.AdaptivePathPromotedDAG, got)
	}

	readDag := &workflow.Task{Streams: map[string]*workflow.Stream{
		"s1": {ID: "s1"},
		"s2": {ID: "s2", ReadDepends: []string{"s1"}},
	}}
	if got := workflow.ComputeAdaptivePath(readDag, []string{"s1", "s2"}); got != workflow.AdaptivePathPromotedDAG {
		t.Fatalf("expected %q for read_depends, got %q", workflow.AdaptivePathPromotedDAG, got)
	}
}

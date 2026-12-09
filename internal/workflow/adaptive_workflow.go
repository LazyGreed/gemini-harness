package workflow

import _ "embed"

// AdaptiveWorkflowContract is the embedded LazyGreed/quintet low-ceremony adaptive workflow contract.
//
//go:embed adaptive_workflow.md
var AdaptiveWorkflowContract string

// QuintetV2Workflow is a compatibility alias for AdaptiveWorkflowContract.
var QuintetV2Workflow = AdaptiveWorkflowContract

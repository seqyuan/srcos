package mcp

import (
	"strings"
	"testing"
)

// The flow read tools (ADR-031) let an agent watch a run it started without
// falling back to reading instance tags. Both must answer over the protocol.

func TestFlowToolsListIsEmptyWithoutRuns(t *testing.T) {
	h := newHarness(t)
	out := h.callTool(t, "srcos_list_flows", `{}`).(map[string]any)
	runs, _ := out["runs"].([]any)
	if len(runs) != 0 {
		t.Fatalf("runs = %v, want none", runs)
	}
}

// An unknown run id is an error with a message that names the run, not a panic
// or an empty object.
func TestFlowStatusRefusesAnUnknownRun(t *testing.T) {
	h := newHarness(t)
	res := h.callToolError(t, "srcos_flow_status", `{"run":"run-2026-01-01-aaaa"}`)
	if !strings.Contains(res, "run-2026-01-01-aaaa") {
		t.Fatalf("error must name the run: %q", res)
	}
}

// The schema requires the run id: an agent that forgot it gets a clear protocol
// error instead of a malformed lookup.
func TestFlowStatusSchemaRequiresRun(t *testing.T) {
	h := newHarness(t)
	res := h.callToolError(t, "srcos_flow_status", `{}`)
	if !strings.Contains(strings.ToLower(res), "run") {
		t.Fatalf("error must mention the missing argument: %q", res)
	}
}

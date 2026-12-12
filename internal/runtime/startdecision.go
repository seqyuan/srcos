package runtime

import (
	"fmt"

	"github.com/seqyuan/srcos/internal/job"
	"github.com/seqyuan/srcos/internal/tool"
)

// StartDecision is what a start request means against the current record of
// the same (user, tool) (ADR-033). One decision function serves all three
// start paths: execute.StartService (HTTP/MCP), `svc start` (CLI) and the
// admin console — so "same params is a no-op" holds everywhere, not just on
// the self-service path.
type StartDecision int

const (
	// StartFresh: no live predecessor — just start.
	StartFresh StartDecision = iota
	// StartNoOp: a live predecessor runs the identical submission — return it
	// without touching the process. This is what makes agent retries, double
	// clicks and page refreshes safe.
	StartNoOp
	// StartReplace: explicit replace — stop the old generation, start a new one.
	StartReplace
	// StartConflict: a live predecessor runs a different submission and the
	// caller did not ask to replace it — refuse (409), don't kill.
	StartConflict
)

// DecideStart compares the incoming submission against the live predecessor.
//
// "Identical" means the effective params (tool defaults filled in) and the
// effective resources — the facts that change what runs. Display name and
// tags do not participate: they are presentation, not execution. A nil job
// (the admin console starts with defaults) compares as the empty submission.
// prev may be nil or terminal; both mean there is nothing to protect.
func DecideStart(prev *Instance, j *job.Job, t *tool.Tool, replace bool) StartDecision {
	if prev == nil || prev.State.Terminal() {
		return StartFresh
	}
	if replace {
		return StartReplace
	}
	if sameSubmission(prev, j, t) {
		return StartNoOp
	}
	return StartConflict
}

// sameSubmission reports whether starting j now would run exactly what prev
// is already running. Both sides are normalized through the *current* tool
// (defaults, ceilings), so the comparison answers "would this start change
// anything", not "were the two request bodies byte-identical".
func sameSubmission(prev *Instance, j *job.Job, t *tool.Tool) bool {
	if j == nil {
		j = &job.Job{}
	}
	prevParams := job.EffectiveParams(&job.Job{Params: prev.Params}, t)
	newParams := job.EffectiveParams(j, t)
	if len(prevParams) != len(newParams) {
		return false
	}
	for k, v := range newParams {
		pv, ok := prevParams[k]
		if !ok || fmt.Sprint(pv) != fmt.Sprint(v) {
			return false
		}
	}
	res := job.EffectiveResources(j, t)
	return prev.RequestedCPU == res.CPU &&
		prev.RequestedMemory == res.Memory &&
		prev.RequestedWalltime == res.Walltime
}

// JobFromRecord rebuilds a service submission from the platform-owned record
// (ADR-030/ADR-033): restart must not depend on anything the tool could have
// rewritten in its workspace. Resources are restored only when the record
// actually carries them (old records may not).
func JobFromRecord(inst *Instance) *job.Job {
	j := &job.Job{
		SchemaVersion: 1,
		Name:          inst.JobName,
		Params:        inst.Params,
		Tags:          inst.Tags,
	}
	if inst.RequestedCPU > 0 || inst.RequestedMemory != "" || inst.RequestedWalltime != "" {
		j.Resources = &tool.Resources{
			CPU:      inst.RequestedCPU,
			Memory:   inst.RequestedMemory,
			Walltime: inst.RequestedWalltime,
		}
	}
	return j
}

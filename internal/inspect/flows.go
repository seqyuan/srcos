package inspect

import (
	"errors"
	"fmt"
	"os"
	"sort"

	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/flow"
	"github.com/seqyuan/srcos/internal/flowrun"
)

// This file is the flow half of the read side (ADR-031): a user's own flow
// runs, rendered from what actually happened (the run record) and from the
// definition archived at start time — never from today's flow.yaml, which may
// have been edited since.
//
// The decision helpers stay in flowrun (ResumeBlocked, ListRunRecords): a page
// that restated them would be a second source of truth for "is this resumable".

// FlowNodeView is one node of a run, as the page shows it.
type FlowNodeView struct {
	ID        string
	State     string
	Layer     int // column in the DAG (0 = no dependencies)
	DependsOn []string
	JobIDs    []string
	Attempts  int
	Error     string
	StartedAt string
	EndedAt   string
	// Signed is whether the node's .sign exists (the escape hatch is the
	// authority; the page says which one it followed).
	Signed bool
}

// FlowRunView is one run with everything the page needs.
type FlowRunView struct {
	ID          string
	FlowID      string
	FlowVersion string
	State       string
	StateLabel  string
	Error       string
	Params      map[string]string
	Samples     int
	StartedAt   string
	EndedAt     string
	Nodes       []FlowNodeView
	// Layers is the column count for rendering; Edges are (from,to) pairs.
	Layers int
	Edges  [][2]string
	// Archived is false when the run predates ADR-031 (or its snapshot is
	// unreadable): nodes are listed but the graph is not drawn from the current
	// flow.yaml, because that would show a structure this run never used.
	Archived bool
	// ResumeBlocked is the reason flowrun would refuse a resume ("" = allowed
	// as far as the shared rule goes).
	ResumeBlocked string
	// CanResume/CanCancel are what the page may offer. Cancel needs a live or
	// claimed run; resume needs the shared rule to pass and a non-live run.
	CanResume bool
	CanCancel bool
}

// FlowRuns lists this user's flow runs, newest first.
func (r *Reader) FlowRuns(username string) ([]FlowRunView, error) {
	dataDir := r.dataDir()
	if dataDir == "" {
		return nil, fmt.Errorf("%w: no data directory is configured", ErrUnavailable)
	}
	records, err := flowrun.ListRunRecords(dataDir, username)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]FlowRunView, 0, len(records))
	for _, rec := range records {
		out = append(out, r.flowRunView(username, rec))
	}
	return out, nil
}

// FlowRun returns one run of this user.
//
// Scope is the user's own run directory: a run id belonging to someone else is
// "not found", never "forbidden" (the read side's rule everywhere).
func (r *Reader) FlowRun(username, runID string) (*FlowRunView, error) {
	dataDir := r.dataDir()
	if dataDir == "" {
		return nil, fmt.Errorf("%w: no data directory is configured", ErrUnavailable)
	}
	if !flow.ValidRunID(runID) {
		return nil, fmt.Errorf("%w: invalid run id", ErrBadRequest)
	}
	rec, err := flow.LoadRun(flow.RecordPath(dataDir, username, runID))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: run %s", ErrNotFound, runID)
		}
		return nil, err
	}
	v := r.flowRunView(username, rec)
	return &v, nil
}

// FlowRunRecord loads the raw record (for the write paths, which need the
// record itself rather than a view).
func (r *Reader) FlowRunRecord(username, runID string) (*flow.Run, error) {
	dataDir := r.dataDir()
	if dataDir == "" || !flow.ValidRunID(runID) {
		return nil, fmt.Errorf("%w: invalid run id", ErrBadRequest)
	}
	rec, err := flowrun.LoadRunRecord(dataDir, username, runID)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: run %s", ErrNotFound, runID)
		}
		return nil, err
	}
	return rec, nil
}

// flowRunView joins the record with the archived definition.
func (r *Reader) flowRunView(username string, rec *flow.Run) FlowRunView {
	dataDir := r.dataDir()
	v := FlowRunView{
		ID:            rec.ID,
		FlowID:        rec.FlowID,
		FlowVersion:   rec.FlowVersion,
		State:         rec.State,
		StateLabel:    FlowStateLabel(rec.State),
		Error:         rec.Error,
		Params:        rec.Params,
		Samples:       rec.Samples,
		ResumeBlocked: flowrun.ResumeBlocked(dataDir, rec),
	}
	if !rec.StartedAt.IsZero() {
		v.StartedAt = rec.StartedAt.UTC().Format("2006-01-02T15:04:05Z")
	}
	if !rec.EndedAt.IsZero() {
		v.EndedAt = rec.EndedAt.UTC().Format("2006-01-02T15:04:05Z")
	}

	// The definition: archived snapshot only (ADR-031).
	def, derr := flow.LoadArchivedFlow(flow.FlowDefsRoot(dataDir), username, rec.ID)
	depth := map[string]int{}
	if derr == nil && def != nil {
		v.Archived = true
		depth, v.Edges = FlowTopology(def)
		for _, d := range depth {
			if d+1 > v.Layers {
				v.Layers = d + 1
			}
		}
	}

	for _, n := range rec.Nodes {
		nv := FlowNodeView{
			ID:       n.ID,
			State:    n.State,
			Layer:    depth[n.ID], // 0 when unarchived: one honest column
			JobIDs:   n.JobIDs,
			Attempts: n.Attempts,
			Error:    n.Error,
			Signed:   flow.IsSigned(flow.SignPath(dataDir, username, rec.ID, n.ID)),
		}
		if !n.StartedAt.IsZero() {
			nv.StartedAt = n.StartedAt.UTC().Format("2006-01-02T15:04:05Z")
		}
		if !n.EndedAt.IsZero() {
			nv.EndedAt = n.EndedAt.UTC().Format("2006-01-02T15:04:05Z")
		}
		if def != nil {
			for _, dn := range def.Nodes {
				if dn.ID == n.ID {
					nv.DependsOn = dn.DependsOn
					break
				}
			}
		}
		v.Nodes = append(v.Nodes, nv)
	}
	// Stable order: by layer then id, so a re-render does not reshuffle.
	sort.SliceStable(v.Nodes, func(a, b int) bool {
		if v.Nodes[a].Layer != v.Nodes[b].Layer {
			return v.Nodes[a].Layer < v.Nodes[b].Layer
		}
		return v.Nodes[a].ID < v.Nodes[b].ID
	})

	// What the page may offer. Cancel is for a run the platform believes is
	// live (the flag it writes also stops an orphaned scheduler's children);
	// resume is for a finished/interrupted one whose shared rule passes.
	v.CanCancel = rec.State == flow.RunRunning
	v.CanResume = rec.State != flow.RunRunning && v.ResumeBlocked == "" &&
		(rec.State == flow.RunFailed || rec.State == flow.RunInterrupted || rec.State == flow.RunCancelled)
	return v
}

// FlowStateLabel maps a run state to a UI label (one vocabulary for the page
// and any other consumer).
func FlowStateLabel(state string) string {
	switch state {
	case flow.RunRunning:
		return "运行中"
	case flow.RunSucceeded:
		return "成功"
	case flow.RunFailed:
		return "失败"
	case flow.RunCancelled:
		return "已取消"
	case flow.RunInterrupted:
		return "中断"
	}
	return state
}

// FlowTopology is the Go port of webui/src/layout.ts's layering: columns are
// DAG layers (dependencies first), ready nodes within a layer are id-sorted.
// Both implementations are pinned by tests to agree, because the canvas and the
// run page must not disagree about what the graph looks like (ADR-031).
func FlowTopology(f *flow.Flow) (map[string]int, [][2]string) {
	indegree := map[string]int{}
	dependents := map[string][]string{}
	ids := map[string]bool{}
	for _, n := range f.Nodes {
		ids[n.ID] = true
		indegree[n.ID] = 0
	}
	var edges [][2]string
	for _, n := range f.Nodes {
		for _, dep := range n.DependsOn {
			if !ids[dep] || dep == n.ID {
				continue
			}
			indegree[n.ID]++
			dependents[dep] = append(dependents[dep], n.ID)
			edges = append(edges, [2]string{dep, n.ID})
		}
	}
	sort.Slice(edges, func(a, b int) bool {
		if edges[a][0] != edges[b][0] {
			return edges[a][0] < edges[b][0]
		}
		return edges[a][1] < edges[b][1]
	})

	depth := map[string]int{}
	var ready []string
	for _, n := range f.Nodes {
		if indegree[n.ID] == 0 {
			ready = append(ready, n.ID)
		}
	}
	sort.Strings(ready)
	layer := 0
	placed := map[string]bool{}
	for len(ready) > 0 {
		for _, id := range ready {
			depth[id] = layer
			placed[id] = true
		}
		var next []string
		for _, id := range ready {
			for _, d := range dependents[id] {
				indegree[d]--
				if indegree[d] == 0 {
					next = append(next, d)
				}
			}
		}
		sort.Strings(next)
		ready = next
		layer++
	}
	// A validated flow has no cycle; an unvalidated one places the leftovers in
	// a final column rather than dropping them.
	for _, n := range f.Nodes {
		if !placed[n.ID] {
			depth[n.ID] = layer
		}
	}
	return depth, edges
}

// dataDir returns the runtime data root (the parent of config/).
func (r *Reader) dataDir() string {
	if r.ConfigDir == "" {
		return ""
	}
	return config.DataDir(r.ConfigDir)
}

// ErrFlowRunsDisabled marks a host without a data directory; the page shows a
// notice instead of an empty list that looks like "you have no runs".
var ErrFlowRunsDisabled = errors.New("flow runs are not available on this host")

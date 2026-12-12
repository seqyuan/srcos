package inspect

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/flow"
)

// FlowTopology must agree with webui/src/layout.ts's topology(). There is no
// JS test runner in this repo, so the agreement is pinned with fixed vectors
// taken from that algorithm's rules: columns are DAG layers, ready nodes within
// a layer are id-sorted, and an unvalidated cycle lands in a trailing column.
func TestFlowTopologyMatchesTheCanvasRule(t *testing.T) {
	cases := []struct {
		name   string
		nodes  []flow.Node
		depth  map[string]int
		layers int
	}{
		{
			name: "linear chain",
			nodes: []flow.Node{
				{ID: "count"},
				{ID: "qc", DependsOn: []string{"count"}},
				{ID: "report", DependsOn: []string{"qc"}},
			},
			depth:  map[string]int{"count": 0, "qc": 1, "report": 2},
			layers: 3,
		},
		{
			name: "diamond: two middles share a layer, sorted by id",
			nodes: []flow.Node{
				{ID: "root"},
				{ID: "zeta", DependsOn: []string{"root"}},
				{ID: "alpha", DependsOn: []string{"root"}},
				{ID: "end", DependsOn: []string{"alpha", "zeta"}},
			},
			depth:  map[string]int{"root": 0, "alpha": 1, "zeta": 1, "end": 2},
			layers: 3,
		},
		{
			name: "cycle: leftovers get one trailing column",
			nodes: []flow.Node{
				{ID: "a", DependsOn: []string{"b"}},
				{ID: "b", DependsOn: []string{"a"}},
				{ID: "solo"},
			},
			depth:  map[string]int{"solo": 0, "a": 1, "b": 1},
			layers: 2,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &flow.Flow{ID: "f", Nodes: c.nodes}
			depth, edges := FlowTopology(f)
			for id, want := range c.depth {
				if depth[id] != want {
					t.Errorf("depth[%s] = %d, want %d (all: %v)", id, depth[id], want, depth)
				}
			}
			if len(depth) != len(c.nodes) {
				t.Errorf("placed %d of %d nodes", len(depth), len(c.nodes))
			}
			// Edges are the real dependencies, sorted, and exclude self/unknown.
			wantEdges := 0
			for _, n := range c.nodes {
				wantEdges += len(n.DependsOn)
			}
			if len(edges) != wantEdges {
				t.Errorf("edges = %v, want %d", edges, wantEdges)
			}
			for i := 1; i < len(edges); i++ {
				if edges[i-1][0] > edges[i][0] || (edges[i-1][0] == edges[i][0] && edges[i-1][1] > edges[i][1]) {
					t.Errorf("edges not sorted: %v", edges)
				}
			}
		})
	}
}

// lifecycle puts a Reader over a temp data dir and writes one run + one
// archived definition, the state a `flow run` leaves behind.
func flowFixture(t *testing.T, archive bool) (*Reader, string) {
	t.Helper()
	configDir := t.TempDir()
	r := &Reader{ConfigDir: configDir}
	dataDir := config.DataDir(configDir)
	user := "alice"
	runID := "run-2026-01-01-aaaa"

	def := &flow.Flow{
		SchemaVersion: 1, ID: "pipe", Version: "1.0.0", Name: "Pipe",
		Nodes: []flow.Node{
			{ID: "count", Tool: "demo"},
			{ID: "qc", Tool: "demo", DependsOn: []string{"count"}},
		},
	}
	if archive {
		if err := flow.ArchiveFlow(flow.FlowDefsRoot(dataDir), user, runID, def); err != nil {
			t.Fatal(err)
		}
	}
	rec := &flow.Run{
		FlowID: "pipe", FlowVersion: "1.0.0", User: user, ID: runID,
		Samples: 2, State: flow.RunFailed, Error: "node qc failed",
		Params:    map[string]string{"transcriptome": "ref"},
		StartedAt: time.Now().Add(-time.Hour), EndedAt: time.Now().Add(-30 * time.Minute),
		Nodes: []flow.NodeState{
			{ID: "count", State: flow.NodeSucceeded, JobIDs: []string{"k-1"}, Attempts: 1},
			{ID: "qc", State: flow.NodeFailed, JobIDs: []string{"k-2"}, Attempts: 2, Error: "exit 3"},
		},
	}
	path := flow.RecordPath(dataDir, user, runID)
	if err := flow.SaveRun(dataDir, path, rec); err != nil {
		t.Fatal(err)
	}
	// The succeeded node's .sign file: the escape hatch the page reports.
	nodeDir := flow.NodeDir(dataDir, user, runID, "count")
	if err := os.MkdirAll(nodeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(flow.SignPath(dataDir, user, runID, "count"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return r, runID
}

func TestFlowRunsReadsRecordAndArchive(t *testing.T) {
	r, runID := flowFixture(t, true)
	runs, err := r.FlowRuns("alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("got %d runs", len(runs))
	}
	v := runs[0]
	if v.ID != runID || v.State != flow.RunFailed || v.StateLabel != "失败" {
		t.Fatalf("view = %+v", v)
	}
	if !v.Archived || v.Layers != 2 || len(v.Edges) != 1 {
		t.Fatalf("graph not rendered from the archive: %+v", v)
	}
	if len(v.Nodes) != 2 || v.Nodes[0].ID != "count" || v.Nodes[1].ID != "qc" {
		t.Fatalf("nodes not layered/sorted: %+v", v.Nodes)
	}
	if !v.Nodes[0].Signed {
		t.Error("count has a .sign file but the view says it is unsigned")
	}
	if v.Nodes[1].Layer != 1 || v.Nodes[1].Attempts != 2 || v.Nodes[1].Error != "exit 3" {
		t.Errorf("qc node = %+v", v.Nodes[1])
	}
	if !v.CanResume {
		t.Errorf("a failed run with no cancel flag should be resumable (blocked=%q)", v.ResumeBlocked)
	}
}

// A run with no archived definition must say so instead of drawing today's
// flow.yaml (ADR-031): the page would otherwise show a structure it never ran.
func TestFlowRunWithoutArchiveIsHonest(t *testing.T) {
	r, runID := flowFixture(t, false)
	v, err := r.FlowRun("alice", runID)
	if err != nil {
		t.Fatal(err)
	}
	if v.Archived {
		t.Fatal("no archive was written, but the view claims one exists")
	}
	if v.Layers != 0 || len(v.Edges) != 0 {
		t.Errorf("an unarchived run must not have a graph: layers=%d edges=%v", v.Layers, v.Edges)
	}
	if len(v.Nodes) != 2 {
		t.Errorf("nodes must still be listed: %+v", v.Nodes)
	}
}

func TestFlowRunIsUserScoped(t *testing.T) {
	r, runID := flowFixture(t, true)
	if _, err := r.FlowRun("bob", runID); err == nil {
		t.Fatal("bob read alice's run")
	}
}

// The archive lives outside the sandbox-mounted run tree (ADR-031): a tool can
// write /flow, so a definition stored under data/flows/<user>/runs would be
// rewritable by the very process it describes.
func TestArchiveIsOutsideTheMountedRunTree(t *testing.T) {
	configDir := t.TempDir()
	dataDir := config.DataDir(configDir)
	mounted := filepath.Join(dataDir, "flows", "alice")
	archive := flow.DefDir(dataDir, "alice", "run-1")
	if rel, err := filepath.Rel(mounted, archive); err == nil && !filepath.IsAbs(rel) && len(rel) > 0 && rel[0] != '.' {
		t.Fatalf("archive %s is inside the rw-mounted tree %s", archive, mounted)
	}
}

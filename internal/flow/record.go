package flow

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/seqyuan/srcos/internal/safefs"
)

// This file is the run record: what a flow run did, and what it still has to do.
//
// Two authorities, deliberately:
//
//   - **the instance records** are the truth about one job (did it run, what did
//     it exit with, what did it write) — SRCOS already keeps them, and a flow
//     must not keep a second copy;
//   - **the node's `.sign` file** is the truth about "this step is done", and it
//     is *human-writable*: `touch` it and the run moves on (annopi's `is_signed`).
//     That escape hatch is the only sane answer when a step cannot be re-run.
//
// So this record holds the *index*: which run, which flow version, which nodes,
// which jobs, and the last decision made about each node.

// Node states in the record.
const (
	NodePending   = "pending"
	NodeRunning   = "running"
	NodeSucceeded = "succeeded"
	NodeFailed    = "failed"
	NodeSkipped   = "skipped" // upstream failed and the node is not `when: always`
)

// Run states.
const (
	RunRunning     = "running"
	RunInterrupted = "interrupted" // owner process is gone; `flow resume` continues it
	RunSucceeded   = "succeeded"
	RunFailed      = "failed"
	RunCancelled   = "cancelled"
)

// CancelName is the flag file that asks a running flow to stop scheduling.
//
// A file rather than a signal or an API call: the process running a flow may be
// a CLI invocation in someone's terminal, and `flow cancel` runs in another
// process entirely. A flag file is the same "filesystem is the database" idiom
// the rest of SRCOS uses, and it is inspectable ("is this run being cancelled?"
// is `ls`).
const CancelName = "cancel"

// NodeState is one node's progress in a run.
type NodeState struct {
	ID    string `yaml:"id"`
	State string `yaml:"state"`
	// JobIDs are the submitted jobs for this node, in submission order: a
	// retried unit appends another id, so the node's history is the list.
	JobIDs []string `yaml:"job_ids,omitempty"`
	// Units is how many attempts each sample unit has had (keyed by the sample
	// segment). It is persisted so a resumed run does not restart a retry
	// budget from zero.
	Units map[string]int `yaml:"units,omitempty"`
	// Attempts counts how many times this node was submitted (a resumed run
	// increments it), so a retry loop is visible rather than mysterious.
	Attempts  int       `yaml:"attempts,omitempty"`
	Error     string    `yaml:"error,omitempty"`
	StartedAt time.Time `yaml:"started_at,omitempty"`
	EndedAt   time.Time `yaml:"ended_at,omitempty"`
}

// AddUnitAttempt records one attempt of one sample unit.
func (n *NodeState) AddUnitAttempt(segment string) {
	if n.Units == nil {
		n.Units = map[string]int{}
	}
	n.Units[segment]++
}

// UnitAttempts returns how many attempts a sample unit has had.
func (n *NodeState) UnitAttempts(segment string) int {
	if n == nil {
		return 0
	}
	return n.Units[segment]
}

// Run is the persisted state of one flow run.
type Run struct {
	FlowID      string `yaml:"flow_id"`
	FlowVersion string `yaml:"flow_version"`
	User        string `yaml:"user"`
	ID          string `yaml:"id"`
	// Samples is how many rows the run expanded.
	Samples int `yaml:"samples"`
	// Params are the user-supplied values, kept so a resume does not need them
	// again (and so the run is reproducible from its own directory).
	Params map[string]string `yaml:"params,omitempty"`
	State  string            `yaml:"state"`
	// Error explains a non-success run state (notably `interrupted`).
	Error string `yaml:"error,omitempty"`
	// OwnerPID/OwnerStart identify the process scheduling this run. A restart
	// (or a CLI flow run that died) leaves a `running` record with a dead owner;
	// the gateway marks it interrupted instead of pretending it still runs.
	OwnerPID   int         `yaml:"owner_pid,omitempty"`
	OwnerStart uint64      `yaml:"owner_start,omitempty"`
	StartedAt  time.Time   `yaml:"started_at"`
	EndedAt    time.Time   `yaml:"ended_at,omitempty"`
	Nodes      []NodeState `yaml:"nodes"`
}

// Node returns a node's state, creating it as pending when it is missing (a run
// record written by an older plan, or a hand-edited file).
func (r *Run) Node(id string) *NodeState {
	for i := range r.Nodes {
		if r.Nodes[i].ID == id {
			return &r.Nodes[i]
		}
	}
	r.Nodes = append(r.Nodes, NodeState{ID: id, State: NodePending})
	return &r.Nodes[len(r.Nodes)-1]
}

// SaveRun writes the record atomically: a run's state is read by the next
// `flow resume` (and by a human), so it must never be half-written.
func SaveRun(root, path string, r *Run) error {
	data, err := yaml.Marshal(r)
	if err != nil {
		return err
	}
	header := "# SRCOS 流程运行记录（flowrun.yaml）\n" +
		"#\n" +
		"# 由 `srcos flow run` 维护；节点完成以 nodes/<节点>/.sign 为准（可以手工 touch 跳过）。\n" +
		"# 这里只记索引：真正的任务状态在 data/instances/ 的实例记录里。\n\n"
	dir := filepath.Dir(path)
	if err := safefs.MkdirAllBeneath(root, dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".flowrun-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() { _ = os.Remove(tmp) }
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if _, err := f.Write(append([]byte(header), data...)); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		cleanup()
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// DefName is the archived flow definition inside data/flow-defs/<user>/<run>/.
const DefName = "flow.yaml"

// DefDir is where one run's definition snapshot is archived (ADR-031).
func DefDir(dataDir, user, runID string) string {
	return filepath.Join(dataDir, "flow-defs", user, runID)
}

// DefPath is the archived definition file for one run.
func DefPath(dataDir, user, runID string) string {
	return filepath.Join(DefDir(dataDir, user, runID), DefName)
}

// FlowDefsRoot is the data directory holding every run's definition snapshot
// (ADR-031). It sits beside data/flows, never inside it: /flow is mounted
// read-write into sandboxes.
func FlowDefsRoot(dataDir string) string {
	return filepath.Join(dataDir, "flow-defs")
}

// ArchiveFlow copies the flow definition to <root>/<user>/<run>/flow.yaml.
//
// root is the flow-defs root (FlowDefsRoot), NOT the run directory: the run
// directory is mounted read-write into sandboxes, so a definition kept there
// could be rewritten by the tools it describes (ADR-031).
func ArchiveFlow(root, user, runID string, f *Flow) error {
	data, err := yaml.Marshal(f)
	if err != nil {
		return err
	}
	header := "# SRCOS 流程定义快照（ADR-031）\n" +
		"#\n" +
		"# 该运行启动时的 flow.yaml 副本，用于按当时的定义渲染历史运行。\n" +
		"# 它不是版本控制：不 pin、不回滚；工具内容仍由外部 git/制品库管理。\n\n"
	dir := filepath.Join(root, user, runID)
	if err := safefs.MkdirAllBeneath(root, dir, 0o755); err != nil {
		return err
	}
	return safefs.WriteFileBeneath(root, filepath.Join(dir, DefName), append([]byte(header), data...), 0o644)
}

// LoadArchivedFlow reads a run's definition snapshot. A missing file is
// reported as such (the UI says "not archived"), never silently replaced by the
// current flow.yaml — that would draw history as a structure it never ran.
func LoadArchivedFlow(root, user, runID string) (*Flow, error) {
	path := filepath.Join(root, user, runID, DefName)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f Flow
	if err := yaml.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &f, nil
}

// LoadRun reads a run record.
func LoadRun(path string) (*Run, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var r Run
	if err := yaml.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &r, nil
}

// IsSigned reports whether a node's completion marker exists.
//
// The marker wins over the record: an operator who touched it has decided, and
// second-guessing that would make the escape hatch useless.
func IsSigned(signPath string) bool {
	info, err := os.Stat(signPath)
	return err == nil && !info.IsDir()
}

// CancelPath is the flag file a `flow cancel` writes.
func CancelPath(dataDir, user, runID string) string {
	return filepath.Join(RunDir(dataDir, user, runID), CancelName)
}

// IsCancelled reports whether a run has been asked to stop scheduling.
func IsCancelled(cancelPath string) bool {
	info, err := os.Stat(cancelPath)
	return err == nil && !info.IsDir()
}

// RequestCancel writes the cancel flag (creating the run directory if needed).
func RequestCancel(root, cancelPath string) error {
	if err := safefs.MkdirAllBeneath(root, filepath.Dir(cancelPath), 0o755); err != nil {
		return err
	}
	f, err := safefs.CreateBeneath(root, cancelPath, 0o666)
	if err != nil {
		return err
	}
	return f.Close()
}

// Sign writes the node's completion marker.
func Sign(root, signPath string) error {
	if err := safefs.MkdirAllBeneath(root, filepath.Dir(signPath), 0o755); err != nil {
		return err
	}
	f, err := safefs.CreateBeneath(root, signPath, 0o666)
	if err != nil {
		return err
	}
	return f.Close()
}

// Summary renders one line per node, for `flow run` output and `flow status`.
func (r *Run) Summary() string {
	out := fmt.Sprintf("run %s · flow %s@%s · user %s · %d sample(s) · %s",
		r.ID, r.FlowID, r.FlowVersion, r.User, r.Samples, r.State)
	if r.Error != "" {
		out += " — " + r.Error
	}
	for _, n := range r.Nodes {
		detail := ""
		if len(n.JobIDs) > 0 {
			detail = fmt.Sprintf(" (%d job(s))", len(n.JobIDs))
		}
		if n.Error != "" {
			detail += " — " + n.Error
		}
		out += fmt.Sprintf("\n  %-14s %s%s", n.ID, n.State, detail)
	}
	return out
}

// SaveFlow writes a flow.yaml, atomically and with the same header the CLI and
// the editor use.
//
// It is the write half of the contract: the canvas in the admin console edits a
// flow through this function, so a flow an administrator drew and a flow someone
// typed by hand are the same file, validated by the same code.
func SaveFlow(path string, f *Flow) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := yaml.Marshal(f)
	if err != nil {
		return err
	}
	header := "# SRCOS 流程定义（flow.yaml，契约见 docs/flow-spec.md）\n" +
		"#\n" +
		"# 流程只引用已注册的工具：节点是工具的一次运行，边是 output → input 的连线。\n" +
		"# 流程里没有 shell、没有模板、不声明 backend —— 那些属于工具。\n" +
		"#\n" +
		"# 由 `srcos flow` 或管理端画布维护；保存前会跑同一套注册期校验。\n\n"
	return safefs.WriteFileAtomicSynced(path, append([]byte(header), data...), 0o644)
}

// Package tool defines the SRCOS tool contract: the in-memory shape of
// tool.yaml plus its validation rules.
//
// The contract itself is documented in docs/tool-spec.md; this package is the
// executable form of it. Validation errors are collected rather than returned
// one at a time, because a tool author fixing a manifest wants the whole list.
package tool

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Kind distinguishes the two shapes of RunUnit (see ADR-003).
type Kind string

const (
	KindTask    Kind = "task"
	KindService Kind = "service"
)

// Backend is where the instance actually runs (ADR-002).
type Backend string

const (
	BackendLocal Backend = "local"
	BackendSGE   Backend = "sge"
	// BackendExternal forwards to a backend that already runs: SRCOS starts
	// nothing, and therefore never stops or reaps it either.
	BackendExternal Backend = "external"
)

// Sandbox is the isolation mechanism; it is an attribute of a backend, not a
// backend of its own (ADR-002/ADR-014).
type Sandbox string

const (
	SandboxNone      Sandbox = "none"
	SandboxBwrap     Sandbox = "bwrap"
	SandboxApptainer Sandbox = "apptainer"
)

// NetworkMode is whether the unit shares the host network namespace.
//
// `bwrap` isolates mount/pid/ipc/uts but, without --unshare-net, the host
// network namespace is shared: a sandboxed task could reach another user's
// loopback service (all instances run as one OS user) or bind a port on
// 0.0.0.0 and bypass the gateway. Tasks therefore default to `none`; a task
// that genuinely needs egress declares `network: host`.
type NetworkMode string

const (
	NetworkHost NetworkMode = "host"
	NetworkNone NetworkMode = "none"
)

// InputType is the frozen type set of interface.inputs (ADR-018: this set is
// frozen in Phase 1, additions only).
type InputType string

const (
	TypeString    InputType = "string"
	TypeInt       InputType = "int"
	TypeFloat     InputType = "float"
	TypeBool      InputType = "bool"
	TypeEnum      InputType = "enum"
	TypeFile      InputType = "file"
	TypeDirectory InputType = "directory"
	TypeDirPath   InputType = "dirpath" // annopi-compatible alias of directory
	TypePath      InputType = "path"    // storage-bound path (ADR-020)
)

// OutputType is deliberately narrower than InputType: outputs are only ever
// files or directories.
type OutputType string

const (
	OutFile      OutputType = "file"
	OutDirectory OutputType = "directory"
)

// Tool is the parsed tool.yaml.
type Tool struct {
	SchemaVersion int    `yaml:"schemaVersion"`
	ID            string `yaml:"id"`
	Version       string `yaml:"version"`
	Name          string `yaml:"name"`
	Description   string `yaml:"description,omitempty"`

	Kind    Kind    `yaml:"kind"`
	Backend Backend `yaml:"backend"`
	Sandbox Sandbox `yaml:"sandbox,omitempty"`
	// Network defaults to none for a bwrap task and host otherwise. A service
	// needs host networking because its ingress is reached over loopback.
	Network NetworkMode `yaml:"network,omitempty"`
	Image   string      `yaml:"image,omitempty"`
	Env     []string    `yaml:"env,omitempty"`

	ROMounts []ROMount `yaml:"ro_mounts,omitempty"`
	Entry    string    `yaml:"entry"`
	// Command is a declarative argv, as an alternative to an entry script:
	// the common "start this app server" case without a work.sh that only
	// re-derives the port and the interpreter path. argv is exec'd directly (no
	// shell), so there is no quoting or injection surface. `${NAME}` references
	// are expanded from the unit's own environment — the values are literally
	// the ones SRCOS injects, so a command and its environment cannot disagree.
	//
	// Exactly one of Command / Entry must be set.
	Command []string `yaml:"command,omitempty"`

	Interface        Interface  `yaml:"interface"`
	RequiresStorages []string   `yaml:"requires_storages,omitempty"`
	Resources        *Resources `yaml:"resources,omitempty"`
	Internal         *Internal  `yaml:"internal,omitempty"`

	Ingress    *Ingress      `yaml:"ingress,omitempty"`
	Lifecycle  *Lifecycle    `yaml:"lifecycle,omitempty"`
	Completion *Completion   `yaml:"completion,omitempty"`
	Workspace  *InitTemplate `yaml:"workspace,omitempty"`
	Home       *InitTemplate `yaml:"home,omitempty"`

	// Agent declares that this service hosts an agent that calls SRCOS's MCP
	// endpoint (A1). When set, an agent token is minted at instance start and
	// revoked when it ends.
	Agent *AgentSpec `yaml:"agent,omitempty"`

	// Environment is the id of a named environment declared in
	// config/environments.yaml: where the interpreter and its libraries live on
	// *this* host. Naming it instead of writing host paths keeps the tool
	// package portable.
	Environment string `yaml:"environment,omitempty"`

	// External, with `backend: external`, points at a backend that already runs.
	// SRCOS only forwards to it (design §3): the "port forwarding" case that
	// used to be a static service card, moved into the tool model so it shares
	// one authorization policy, one audit stream and one catalogue.
	External *ExternalSpec `yaml:"external,omitempty"`

	// Root is the package root, relative to this manifest's directory. Empty
	// means the manifest directory itself. A tool whose UI and heavy-compute
	// scripts live in sibling subdirectories (ui/ and task/) sets root: .. so
	// SRCOS mounts the shared package root at /tool and relative paths in both
	// components resolve the same way. SRCOS does not version or snapshot it;
	// root is only a reference for the mount.
	Root string `yaml:"root,omitempty"`

	// Dir is the tool package directory this manifest was loaded from. It is
	// not part of tool.yaml.
	Dir string `yaml:"-"`
	// PackageRoot is the resolved absolute root mounted at /tool. It is Root
	// resolved against Dir; empty Root means Dir.
	PackageRoot string `yaml:"-"`
	// EntryRel is Entry resolved relative to PackageRoot. It lets a component
	// manifest keep writing `entry: work.sh` while the mounted root is its
	// parent (the sandbox path becomes /tool/task/work.sh).
	EntryRel string `yaml:"-"`
	// Digest is a content hash of the package (see Digest), computed at load.
	// Like Dir it is not part of tool.yaml: it describes the files, not the
	// declaration.
	Digest string `yaml:"-"`
	// lifecycleDefaults records the lifecycle fields Validate filled with a
	// platform default because the tool left them empty (D3). Not part of
	// tool.yaml; the CLI prints it so a default ceiling is never silent.
	lifecycleDefaults []string
}

// LifecycleDefaultsApplied reports the lifecycle fields Validate filled with a
// platform default (restart=on-failure, max_lifetime=12h) because the tool left
// them empty. `tool validate` / `tool list` print these so the default is
// explained, not silently applied (D3).
func (t *Tool) LifecycleDefaultsApplied() []string { return t.lifecycleDefaults }

// AgentSpec declares what an agent hosted by this service needs from SRCOS
// (A1). It exists so a hosted agent does not have to be handed a user-level
// credential: SRCOS mints one whose scopes and allowlist come from *here*, so it
// is a subset of its owner's permissions by construction, hands it to the
// sandbox as a file in the virtual home, and revokes it when the instance ends.
type AgentSpec struct {
	// MCP is the scope set the minted token carries: read and/or submit.
	MCP []string `yaml:"mcp"`
	// Tools narrows submit to these tool ids (empty = every tool the owner may
	// use). It can only narrow — the owner's Grant is still the outer bound, and
	// the usual tool × user checks run at submit time.
	Tools []string `yaml:"tools,omitempty"`
}

// ExternalSpec is the endpoint of a backend that already runs.
//
// The host must be loopback: SRCOS's routing table accepts loopback targets
// only, because a record is a file any local process can rewrite — the dial-time
// allowlist (SafeDialContext) is the real boundary, but keeping the table
// loopback-only means a tampered record cannot turn the gateway into a forwarder
// to anything else. Reaching a backend on another host is a *static card* today
// (or an ssh -L forwarder in front of it).
type ExternalSpec struct {
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
}

// Endpoint renders the target as host:port.
func (e *ExternalSpec) Endpoint() string {
	return net.JoinHostPort(e.Host, strconv.Itoa(e.Port))
}

// ROMount mounts a host path read-only into the sandbox. This is for
// *environment* (conda, module, .sif), never for data — data goes through
// storages (see AGENTS.md: 环境与数据要分开).
type ROMount struct {
	Host        string `yaml:"host"`
	SandboxPath string `yaml:"sandbox_path"`
}

// Interface is the machine-readable signature. Its json tags mirror the yaml
// ones because the same shape is served over HTTP and (in Phase 3.5) exposed as
// an MCP schema — three consumers, one spelling (ADR-018).
type Interface struct {
	Inputs  []Input  `yaml:"inputs,omitempty" json:"inputs,omitempty"`
	Outputs []Output `yaml:"outputs,omitempty" json:"outputs,omitempty"`
}

type Input struct {
	Name        string    `yaml:"name" json:"name"`
	Type        InputType `yaml:"type" json:"type"`
	Label       string    `yaml:"label,omitempty" json:"label,omitempty"`
	Description string    `yaml:"description,omitempty" json:"description,omitempty"`
	Required    bool      `yaml:"required,omitempty" json:"required,omitempty"`
	Default     any       `yaml:"default,omitempty" json:"default,omitempty"`

	// type: enum
	Values []string `yaml:"values,omitempty" json:"values,omitempty"`
	// type: int|float
	Min *float64 `yaml:"min,omitempty" json:"min,omitempty"`
	Max *float64 `yaml:"max,omitempty" json:"max,omitempty"`
	// type: path (required) — comma-separated storage ids
	From string `yaml:"from,omitempty" json:"from,omitempty"`
	// type: path — file | directory
	Select string `yaml:"select,omitempty" json:"select,omitempty"`
	// type: file|directory|path — required file names to validate
	Files []string `yaml:"files,omitempty" json:"files,omitempty"`
}

type Output struct {
	Name        string     `yaml:"name" json:"name"`
	Type        OutputType `yaml:"type" json:"type"`
	Label       string     `yaml:"label,omitempty" json:"label,omitempty"`
	Description string     `yaml:"description,omitempty" json:"description,omitempty"`
	Provides    []string   `yaml:"provides,omitempty" json:"provides,omitempty"`
}

type Resources struct {
	CPU int `yaml:"cpu" json:"cpu"`
	// Memory is a human-readable size ("32Gi", "512M"); ParseMemory is the only
	// reader, so the unit grammar is defined in one place.
	Memory   string `yaml:"memory" json:"memory"`
	Walltime string `yaml:"walltime,omitempty" json:"walltime,omitempty"`
	Queue    string `yaml:"queue,omitempty" json:"queue,omitempty"`
	GPU      int    `yaml:"gpu,omitempty" json:"gpu,omitempty"`
	// HMem and VMem are legacy annopi spellings. They are rejected at
	// registration rather than silently ignored; resources.memory is the one
	// applied value.
	HMem string `yaml:"h_vmem,omitempty" json:"h_vmem,omitempty"`
	VMem string `yaml:"v_mem,omitempty" json:"v_mem,omitempty"`
}

// EnvNameSuffix normalizes a parameter/output name into its environment
// variable suffix: uppercase, -→_. One rule, shared by SRCOS_PARAM_* and
// SRCOS_OUTPUT_* (job.envName) and by the registration-time collision check.
func EnvNameSuffix(name string) string {
	return strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// Res returns the tool's declared resources by value, or the zero value when
// the tool declared none. Resources is a pointer so registration can tell
// "declared" from "absent" (backend: external must not declare it); every
// consumer that just wants the numbers reads through Res so a nil never
// panics. The zero value is meaningful: cpu 0 / memory "" means "no ceiling
// declared here", which is exactly what an external tool has.
func (t *Tool) Res() Resources {
	if t == nil || t.Resources == nil {
		return Resources{}
	}
	return *t.Resources
}

// Internal is advisory: SRCOS validates the combination but never executes
// the tool's internal parallelism itself (ADR-005).
type Internal struct {
	Executor    string `yaml:"executor"` // local | qsubsge
	Parallelism int    `yaml:"parallelism,omitempty"`
}

type Ingress struct {
	// Port is the port the app would like to bind *inside its unit*. It is
	// optional, and only a preference: on `local` the platform assigns
	// SRCOS_PORT and the app must listen on that; on `sge` two service jobs can
	// land on one node, so the job prefers this port and falls back to a free
	// one, publishing whichever it got. Local-only tools should simply omit it.
	Port        int          `yaml:"port,omitempty"`
	Healthcheck *Healthcheck `yaml:"healthcheck,omitempty"`
	// BackendPath is the prefix the backend itself expects (the same meaning as
	// the static service card option). Empty means "the app is served at its
	// root", which is the normal case for a service instance: SRCOS strips its
	// own /proxy/<user>/<tool> prefix before forwarding.
	//
	// It is deliberately *not* the healthcheck path: the probe path says where to
	// knock, not where the app lives.
	BackendPath string `yaml:"backend_path,omitempty"`
	// WebSocket allows protocol upgrades through the proxy. Nil means enabled:
	// an app server usually needs it and the upgrade path is harmless when
	// nothing asks for one.
	WebSocket *bool `yaml:"websocket,omitempty"`
	// BWLimit caps this instance's bandwidth in bytes/sec (0 = unlimited). It
	// is enforced by the shared proxy path, so an instance and a static card
	// behave the same.
	BWLimit int64 `yaml:"bwlimit,omitempty"`
}

// WebSocketEnabled reports whether the proxy should allow protocol upgrades.
func (i *Ingress) WebSocketEnabled() bool {
	if i == nil || i.WebSocket == nil {
		return true
	}
	return *i.WebSocket
}

// HealthcheckPath is the probe path, defaulting to the root.
func (i *Ingress) HealthcheckPath() string {
	if i == nil || i.Healthcheck == nil || i.Healthcheck.Path == "" {
		return "/"
	}
	return i.Healthcheck.Path
}

type Healthcheck struct {
	Path         string `yaml:"path,omitempty"`
	Timeout      string `yaml:"timeout,omitempty"`
	StartupGrace string `yaml:"startup_grace,omitempty"`
}

type Lifecycle struct {
	Restart     string `yaml:"restart,omitempty"`
	MaxLifetime string `yaml:"max_lifetime,omitempty"`
	IdleTTL     string `yaml:"idle_ttl,omitempty"`
}

// Completion is the doneWhen escape hatch (ADR-006).
//
// The hatching case where a tool cannot block (e.g. it submits child jobs and
// returns) declares a probe instead: exit code 0 then only means "submission
// succeeded", and SRCOS waits for the probe before marking success.
type Completion struct {
	DoneWhen        *DoneWhen `yaml:"doneWhen,omitempty"`
	DoneWhenTimeout string    `yaml:"doneWhenTimeout,omitempty"`
}

// DoneWhenType enumerates the built-in probe kinds (tool-spec §7.3).
type DoneWhenType string

const (
	DoneWhenFileExists  DoneWhenType = "file_exists"
	DoneWhenDirNonEmpty DoneWhenType = "dir_nonempty"
	DoneWhenExitCode    DoneWhenType = "exit_code"
)

type DoneWhen struct {
	Type DoneWhenType `yaml:"type"`
	Path string       `yaml:"path,omitempty"`
}

// ValidateDoneWhen is the registration-time check for a completion probe.
//
// An unknown type used to fall through probeSatisfied's default branch, where
// any existing path counted as success. That turned a typo (`file_exist`) into
// a silent "task finished" instead of a manifest error.
func ValidateDoneWhen(dw *DoneWhen) error {
	if dw == nil {
		return nil
	}
	switch dw.Type {
	case DoneWhenFileExists, DoneWhenDirNonEmpty:
		if strings.TrimSpace(dw.Path) == "" {
			return fmt.Errorf("doneWhen type %s requires path", dw.Type)
		}
		if !pathIsAbs(dw.Path) {
			return fmt.Errorf("doneWhen path %q must be an absolute sandbox path", dw.Path)
		}
	case DoneWhenExitCode:
		if strings.TrimSpace(dw.Path) != "" {
			return fmt.Errorf("doneWhen type exit_code does not take a path (got %q)", dw.Path)
		}
	default:
		return fmt.Errorf("doneWhen type must be one of file_exists|dir_nonempty|exit_code, got %q", dw.Type)
	}
	return nil
}

type InitTemplate struct {
	InitFrom string `yaml:"init_from,omitempty"`
}

var (
	idRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	nameRe = regexp.MustCompile(`^[a-z0-9_][a-z0-9_-]*$`)
)

// CheckValue validates one value against this input's declared type and range.
//
// It lives here rather than in package job so that both a tool-level `default`
// and a job-supplied value are checked by the same code: registration must
// reject a default that contradicts its own declaration.
//
// Numbers arrive as json.Number when they come from job.json, so the numeric
// cases accept that spelling too.
func (in Input) CheckValue(v any) error {
	switch in.Type {
	case TypeString, TypeFile, TypeDirectory, TypeDirPath, TypePath:
		if _, ok := v.(string); !ok {
			return fmt.Errorf("want a string for type %s, got %T", in.Type, v)
		}
	case TypeBool:
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("want a boolean, got %T", v)
		}
	case TypeEnum:
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("want a string, got %T", v)
		}
		for _, allowed := range in.Values {
			if s == allowed {
				return nil
			}
		}
		return fmt.Errorf("%q is not one of %v", s, in.Values)
	case TypeInt:
		if _, err := integerOf(v); err != nil {
			return err
		}
	case TypeFloat:
		if _, err := numeric(v); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown type %q", in.Type)
	}

	if in.Type == TypeInt || in.Type == TypeFloat {
		n, _ := numeric(v)
		if in.Min != nil && n < *in.Min {
			return fmt.Errorf("%v is below min %v", n, *in.Min)
		}
		if in.Max != nil && n > *in.Max {
			return fmt.Errorf("%v is above max %v", n, *in.Max)
		}
	}
	return nil
}

func numeric(v any) (float64, error) {
	switch x := v.(type) {
	case json.Number:
		return x.Float64()
	case float64:
		return x, nil
	case float32:
		return float64(x), nil
	case int:
		return float64(x), nil
	case int64:
		return float64(x), nil
	case string:
		return strconv.ParseFloat(strings.TrimSpace(x), 64)
	default:
		return 0, fmt.Errorf("want a number, got %T", v)
	}
}

// The float64 forms of int64's bounds. 2^63 is exactly representable and is one
// past MaxInt64, so `f >= int64UpperBound` is the correct "does not fit" test:
// `f > float64(math.MaxInt64)` would compare against 2^63 as well and then let
// int64(f) overflow. -2^63 *is* MinInt64, so it stays valid.
const (
	int64UpperBound = 9223372036854775808.0  // 2^63
	int64LowerBound = -9223372036854775808.0 // -2^63 == MinInt64
)

// integerOf reads an integer without going through float64.
//
// Going through float64 used to accept 2^53+1 as "an integer" while rounding it
// to 2^53 — so the value the validator accepted and the value the tool received
// (SRCOS_PARAM_* keeps the original text) were different numbers — and it made
// int64 overflow undefined. json.Number.Int64 is exact; a literal that is not an
// integer literal ("12.0", "1e3") is read *exactly* as a rational, so neither a
// fractional literal nor one beyond int64 can be rounded into an accepted value.
// "12.0" stays accepted: submissions that serialize an integer that way exist.
func integerOf(v any) (int64, error) {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, nil
		}
		return integralLiteral(x.String())
	case int:
		return int64(x), nil
	case int64:
		return x, nil
	case float64:
		return integralFloat(x)
	case float32:
		return integralFloat(float64(x))
	case string:
		s := strings.TrimSpace(x)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, nil
		}
		return integralLiteral(s)
	default:
		return 0, fmt.Errorf("want an integer, got %T", v)
	}
}

// integralLiteral reads a decimal literal exactly and requires it to be a whole
// number that fits in int64. big.Rat parses "12.0", "1e3" and "1.5" without the
// rounding float64 would apply (which is how 9007199254740992.5 used to become
// 9007199254740992).
func integralLiteral(s string) (int64, error) {
	if s == "" || strings.Contains(s, "/") {
		// big.Rat also parses a rational ("4/2"); a contract value does not.
		return 0, fmt.Errorf("want an integer, got %q", s)
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return 0, fmt.Errorf("want an integer, got %q", s)
	}
	if !r.IsInt() {
		return 0, fmt.Errorf("want an integer, got %s", s)
	}
	num := r.Num()
	if !num.IsInt64() {
		return 0, fmt.Errorf("%s does not fit in a 64-bit integer", s)
	}
	return num.Int64(), nil
}

// integralFloat accepts a float that already holds an exact int64.
func integralFloat(f float64) (int64, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return 0, fmt.Errorf("want an integer, got %v", f)
	}
	if f >= int64UpperBound || f < int64LowerBound {
		return 0, fmt.Errorf("%v does not fit in a 64-bit integer", f)
	}
	return int64(f), nil
}

// Load reads and validates a tool.yaml from dir.
func Load(dir string) (*Tool, error) {
	path := filepath.Join(dir, "tool.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// Strict decoding: an unknown key is a registration error, not something to
	// ignore. tool.yaml is the contract, and a silently-dropped key is the worst
	// kind of mistake — the author believes they configured something (a typo
	// like `maxLifetime` for `max_lifetime`, or a `grants:` block the platform
	// has never supported) while the runtime never saw it. "错误在注册时暴露，
	// 不在运行时" is the same rule the rest of this package follows.
	var t Tool
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&t); err != nil {
		// An empty (or comments-only) manifest is not a parse error; let
		// Validate report the missing required fields with its own message.
		if !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s: %w%s", path, err, unknownFieldHint(err))
		}
	}
	t.Dir = dir
	if err := t.resolvePackageRoot(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := t.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	digest, err := Digest(t.PackageRootDir())
	if err != nil {
		return nil, fmt.Errorf("%s: digest: %w", path, err)
	}
	t.Digest = digest
	return &t, nil
}

// PackageRootDir is the directory mounted at /tool. It falls back to Dir for
// tools constructed by hand (tests) or for a manifest without a root.
func (t *Tool) PackageRootDir() string {
	if t.PackageRoot != "" {
		return t.PackageRoot
	}
	return t.Dir
}

// EntryPath is the entry script relative to the package root.
func (t *Tool) EntryPath() string {
	if t.EntryRel != "" {
		return t.EntryRel
	}
	return t.Entry
}

// resolvePackageRoot resolves `root` against the manifest directory and checks
// that `entry` stays inside it. It is the registration-time half of the shared
// package root: a component in ui/ or task/ can say `root: ..` and still use
// `entry: work.sh`, without the runtime ever seeing a `..` path.
func (t *Tool) resolvePackageRoot() error {
	root := strings.TrimSpace(t.Root)
	if root == "" {
		root = "."
	}
	if filepath.IsAbs(root) {
		return fmt.Errorf("root %q must be relative to the manifest directory", t.Root)
	}
	absDir, err := filepath.Abs(t.Dir)
	if err != nil {
		return fmt.Errorf("resolve manifest directory %q: %w", t.Dir, err)
	}
	absRoot := filepath.Clean(filepath.Join(absDir, filepath.FromSlash(root)))
	// The root is a shared package root, not an arbitrary mount source: it must
	// be the manifest directory itself or one of its ancestors. A sibling
	// package is not a shared root.
	relDir, err := filepath.Rel(absRoot, absDir)
	if err != nil || relDir == ".." || strings.HasPrefix(relDir, ".."+string(filepath.Separator)) || filepath.IsAbs(relDir) {
		return fmt.Errorf("root %q must be the manifest directory or an ancestor of it", root)
	}
	fi, err := os.Stat(absRoot)
	if err != nil {
		return fmt.Errorf("root %q: %w", root, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("root %q is not a directory", root)
	}
	t.PackageRoot = absRoot

	if t.Entry == "" {
		return nil
	}
	if filepath.IsAbs(t.Entry) {
		return fmt.Errorf("entry %q must be relative to the manifest directory", t.Entry)
	}
	entryAbs := filepath.Clean(filepath.Join(absDir, filepath.FromSlash(t.Entry)))
	rel, err := filepath.Rel(absRoot, entryAbs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("entry %q escapes the package root %q", t.Entry, absRoot)
	}
	t.EntryRel = filepath.ToSlash(rel)
	return nil
}

// unknownFieldHint turns the one mistake that has actually happened — writing
// authorization into tool.yaml — into an actionable message. Authorization is a
// platform policy (config/grants.yaml): a tool package cannot grant itself.
func unknownFieldHint(err error) string {
	if strings.Contains(err.Error(), "field grants not found") {
		return "\n  authorization lives in config/grants.yaml (or `srcos grant`), not in tool.yaml — a tool package cannot grant itself"
	}
	return ""
}

// discoveryTTL is how long a catalogue scan is reused. Tool packages are
// administrator-managed assets; a list/detail request does not need to re-parse
// every YAML and stat every file. A short TTL keeps a newly installed tool
// visible within seconds without turning every request into a directory walk.
var discoveryTTL = 2 * time.Second

var discoveryCache struct {
	mu    sync.Mutex
	root  string
	at    time.Time
	tools []*Tool
}

// ResetDiscoveryCache makes the next Discover read the filesystem. Tests that
// rewrite a tool package in place call it; production relies on the TTL.
func ResetDiscoveryCache() {
	discoveryCache.mu.Lock()
	discoveryCache.root = ""
	discoveryCache.tools = nil
	discoveryCache.mu.Unlock()
}

// Discover scans a tools directory for tool manifests.
//
// Two layouts are supported:
//
//	<root>/<tool>/tool.yaml                 a single-tool package
//	<root>/<pkg>/<component>/tool.yaml      a shared package with components
//
// A component manifest that wants the shared root mounted at /tool sets
// `root: ..` (see Tool.Root). Discovery is deliberately one level deep below a
// package: components live in direct subdirectories, not in arbitrary trees.
func Discover(root string) ([]*Tool, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	discoveryCache.mu.Lock()
	if discoveryCache.root == absRoot && time.Since(discoveryCache.at) < discoveryTTL {
		cached := append([]*Tool(nil), discoveryCache.tools...)
		discoveryCache.mu.Unlock()
		return cached, nil
	}
	discoveryCache.mu.Unlock()

	tools, err := discover(absRoot)
	if err != nil {
		return nil, err
	}
	discoveryCache.mu.Lock()
	discoveryCache.root = absRoot
	discoveryCache.at = time.Now()
	discoveryCache.tools = append([]*Tool(nil), tools...)
	discoveryCache.mu.Unlock()
	return tools, nil
}

func discover(absRoot string) ([]*Tool, error) {
	entries, err := os.ReadDir(absRoot)
	if err != nil {
		return nil, err
	}
	var tools []*Tool
	seen := map[string]string{}
	add := func(dir string, nested bool) error {
		manifest := filepath.Join(dir, "tool.yaml")
		if _, err := os.Stat(manifest); err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		t, err := loadRegistered(absRoot, dir)
		if err != nil {
			return err
		}
		if nested && strings.TrimSpace(t.Root) == "" {
			// A subdirectory is only a component when it declares the shared
			// package root. Without this rule, a testdata/vendor/example manifest
			// hidden one level down would become a registered tool by accident.
			return nil
		}
		if prev, dup := seen[t.ID]; dup {
			return fmt.Errorf("duplicate tool id %q: %s and %s", t.ID, prev, dir)
		}
		seen[t.ID] = dir
		tools = append(tools, t)
		return nil
	}
	for _, e := range entries {
		if !e.IsDir() || digestSkip[e.Name()] || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		pkg := filepath.Join(absRoot, e.Name())
		if err := add(pkg, false); err != nil {
			return nil, err
		}
		subs, err := os.ReadDir(pkg)
		if err != nil {
			continue
		}
		for _, se := range subs {
			if !se.IsDir() || digestSkip[se.Name()] || strings.HasPrefix(se.Name(), ".") {
				continue
			}
			if err := add(filepath.Join(pkg, se.Name()), true); err != nil {
				return nil, err
			}
		}
	}
	return tools, nil
}

// loadRegistered loads a manifest and applies the one rule that needs the tools
// directory: the package root must not escape it. A component may point at its
// parent package (root: ..), but a manifest must not turn /tool into the whole
// tools tree or an arbitrary host directory.
func loadRegistered(absRoot, dir string) (*Tool, error) {
	t, err := Load(dir)
	if err != nil {
		return nil, err
	}
	root := t.PackageRootDir()
	rel, err := filepath.Rel(absRoot, root)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return nil, fmt.Errorf("tool %s: root %q must be below the tools directory %q", t.ID, root, absRoot)
	}
	return t, nil
}

// Find returns the tool with the given id under root.
//
// The id is the only user-controlled component of the path (it arrives from a
// URL, an agent token's allowlist, or a workspace directory name). Validate it
// against the same grammar registration uses, so a value like `../other` can
// never turn the lookup into a directory traversal outside root.
//
// The fast path is the single-tool layout <root>/<id>/tool.yaml. A shared
// package's components live one level deeper, so a miss falls back to a full
// Discover; that is the price of allowing `ui/tool.yaml` + `task/tool.yaml`
// without an index file.
func Find(root, id string) (*Tool, error) {
	if !idRe.MatchString(id) {
		return nil, fmt.Errorf("invalid tool id %q", id)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(absRoot, id)
	if _, err := os.Stat(filepath.Join(dir, "tool.yaml")); err == nil {
		return loadRegistered(absRoot, dir)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	tools, err := Discover(absRoot)
	if err != nil {
		return nil, err
	}
	if t := FindIn(tools, id); t != nil {
		return t, nil
	}
	return nil, fmt.Errorf("tool %q not found under %s", id, root)
}

// FindIn is Find over an already-discovered set (avoids re-reading the disk).
func FindIn(tools []*Tool, id string) *Tool {
	for _, t := range tools {
		if t.ID == id {
			return t
		}
	}
	return nil
}

// Validate applies every registration-time rule from tool-spec §9.
func (t *Tool) Validate() error {
	var problems []string
	bad := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }

	if t.SchemaVersion != 1 {
		bad("schemaVersion must be 1, got %d", t.SchemaVersion)
	}
	if !idRe.MatchString(t.ID) {
		bad("id %q must match %s", t.ID, idRe)
	}
	if t.Root != "" && filepath.IsAbs(t.Root) {
		bad("root %q must be relative to the manifest directory", t.Root)
	}
	if t.Entry != "" && filepath.IsAbs(t.Entry) {
		bad("entry %q must be relative to the manifest directory", t.Entry)
	}
	if t.Name == "" {
		bad("name is required")
	}
	if t.Completion != nil {
		if err := ValidateDoneWhen(t.Completion.DoneWhen); err != nil {
			bad("completion.%v", err)
		}
		if t.Completion.DoneWhenTimeout != "" {
			if secs, err := ParseWalltime(t.Completion.DoneWhenTimeout); err != nil {
				bad("completion.doneWhenTimeout: %v", err)
			} else if secs <= 0 {
				bad("completion.doneWhenTimeout must be greater than zero")
			}
		}
	}
	// resources describe what SRCOS runs. An external backend runs nothing, so
	// declaring them there would be dead configuration.
	external := t.Backend == BackendExternal
	if !external {
		if t.Resources == nil {
			bad("resources is required: SRCOS enforces cpu/memory (and walltime for tasks) at the unit boundary")
		}
		res := t.Res()
		if _, err := ParseWalltimeOrZero(res.Walltime); err != nil {
			bad("resources.walltime: %v", err)
		}
		if _, err := ParseMemory(res.Memory); err != nil {
			bad("resources.memory: %v", err)
		}
		if res.CPU < 1 {
			bad("resources.cpu must be >= 1, got %d", res.CPU)
		}
		if res.GPU < 0 {
			bad("resources.gpu must not be negative, got %d", res.GPU)
		}
		if res.HMem != "" || res.VMem != "" {
			bad("resources.h_vmem/v_mem are legacy aliases and are not applied; use resources.memory")
		}
	}

	// ── kind ────────────────────────────────────────────────────────────
	switch t.Kind {
	case KindTask:
		if t.Ingress != nil {
			bad("kind: task must not declare ingress (tasks have no port)")
		}
		if t.Lifecycle != nil {
			bad("kind: task must not declare lifecycle (use resources.walltime)")
		}
		if t.Res().Walltime == "" {
			bad("kind: task requires resources.walltime")
		}
	case KindService:
		if t.Ingress == nil {
			bad("kind: service requires ingress")
		}
		if t.Lifecycle == nil && !external {
			bad("kind: service requires lifecycle")
		}
		// Fields the runtime never reads for a service are dead configuration,
		// not harmless extras: reject them with the reason and the alternative
		// (the same rule tool-spec §9 already applies to external backends).
		if t.Completion != nil {
			bad("kind: service cannot declare completion: a service has no exit code to judge (its lifetime is lifecycle, its readiness is ingress.healthcheck)")
		}
		if len(t.Interface.Outputs) > 0 {
			bad("kind: service cannot declare interface.outputs: a service has no artifact list (write results under /workspace and browse them)")
		}
		if t.Internal != nil {
			bad("internal.executor describes a tool's own fan-out; it only applies to kind: task")
		}
	default:
		bad("kind must be %q or %q, got %q", KindTask, KindService, t.Kind)
	}

	// ── backend / sandbox ───────────────────────────────────────────────
	switch t.Backend {
	case BackendLocal, BackendSGE, BackendExternal:
	default:
		bad("backend must be %q, %q or %q, got %q", BackendLocal, BackendSGE, BackendExternal, t.Backend)
	}
	// ── external（转发一个已经跑着的后端）─────────────────
	//
	// It runs nothing, so everything that describes *how to run* something is
	// dead configuration rather than a harmless extra.
	if t.Backend == BackendExternal {
		if t.Kind != KindService {
			bad("backend: external must be kind: service (a forwarded backend has an endpoint)")
		}
		if t.External == nil {
			bad("backend: external requires an `external: {host, port}` block")
		} else {
			if !isLoopbackHost(t.External.Host) {
				bad("external.host must be loopback (got %q) — reaching another host is a static service card's job, "+
					"or an ssh -L forwarder in front of it", t.External.Host)
			}
			if t.External.Port <= 0 || t.External.Port > 65535 {
				bad("external.port %d is out of range", t.External.Port)
			}
		}
		if t.Entry != "" || len(t.Command) > 0 {
			bad("backend: external starts nothing, so entry/command would never run")
		}
		if t.Environment != "" {
			bad("backend: external starts nothing, so environment would never be used")
		}
		if t.Agent != nil {
			bad("backend: external runs no unit, so it cannot host an agent")
		}
		if t.Network != "" {
			bad("backend: external starts nothing, so network would never be used")
		}
		if len(t.RequiresStorages) > 0 {
			bad("backend: external runs no unit, so requires_storages would never be mounted")
		}
		if t.Resources != nil {
			bad("backend: external starts nothing, so resources would never be applied (the forwarded backend owns its own footprint)")
		}
		if t.Workspace != nil {
			bad("backend: external runs no unit, so workspace.init_from would never be used")
		}
		if t.Home != nil {
			bad("backend: external runs no unit, so home.init_from would never be used")
		}
		if t.Lifecycle != nil {
			bad("backend: external is not owned by SRCOS; lifecycle does not apply (the forwarded backend's lifetime is its own)")
		}
		if t.Ingress == nil {
			bad("backend: external requires ingress (healthcheck / backend_path)")
		}
	} else if t.External != nil {
		bad("external is only meaningful with backend: external")
	}
	switch t.Sandbox {
	case "":
		t.Sandbox = SandboxNone
	case SandboxNone, SandboxBwrap, SandboxApptainer:
	default:
		bad("sandbox must be one of none|bwrap|apptainer, got %q", t.Sandbox)
	}
	if t.Sandbox == SandboxApptainer && t.Image == "" {
		bad("sandbox: apptainer requires image")
	}
	// Network default is fail-closed where the runtime can enforce it: a task
	// under bwrap gets its own network namespace unless it explicitly asks for
	// host networking. Services need the host namespace for their ingress.
	switch t.Network {
	case "":
		if t.Kind == KindTask && t.Sandbox == SandboxBwrap {
			t.Network = NetworkNone
		} else {
			t.Network = NetworkHost
		}
	case NetworkHost, NetworkNone:
	default:
		bad("network must be one of host|none, got %q", t.Network)
	}
	if t.Network == NetworkNone && t.Sandbox == SandboxNone {
		bad("network: none requires a mount namespace (sandbox: bwrap|apptainer); sandbox: none cannot enforce it")
	}
	if t.Network == NetworkNone && t.Kind == KindService {
		bad("kind: service requires network: host — its ingress is reached over loopback; " +
			"services with an isolated network need a Unix-socket ingress, which is not implemented yet")
	}
	if t.Ingress != nil && t.Ingress.BackendPath != "" && !pathIsAbs(t.Ingress.BackendPath) {
		bad("ingress.backend_path must be absolute, got %q", t.Ingress.BackendPath)
	}
	if t.Ingress != nil && t.Ingress.Port < 0 {
		bad("ingress.port must be >= 0 (it is a preference for sge; local assigns SRCOS_PORT), got %d", t.Ingress.Port)
	}
	if t.Ingress != nil && t.Ingress.BWLimit < 0 {
		bad("ingress.bwlimit must be >= 0 bytes/sec (0 = unlimited), got %d", t.Ingress.BWLimit)
	}
	if t.Sandbox != SandboxApptainer && t.Image != "" {
		bad("image is only meaningful with sandbox: apptainer (got sandbox: %s)", t.Sandbox)
	}

	// ── agent (A1) ────────────────────────────────────────
	// Only a service can host an agent: the credential's lifetime is the
	// instance's, and only a long-running unit has one.
	if t.Agent != nil {
		if t.Kind != KindService {
			bad("agent is only meaningful for kind: service (a hosted agent is a long-running unit)")
		}
		submit := false
		for _, sc := range t.Agent.MCP {
			switch strings.TrimSpace(sc) {
			case "read":
			case "submit":
				submit = true
			default:
				bad("agent.mcp must be read|submit, got %q", sc)
			}
		}
		if len(t.Agent.MCP) == 0 {
			bad("agent.mcp must name at least one scope (read|submit)")
		}
		if len(t.Agent.Tools) > 0 && !submit {
			bad("agent.tools narrows submit, so agent.mcp must include submit")
		}
		for _, id := range t.Agent.Tools {
			if !idRe.MatchString(id) {
				bad("agent.tools entry %q must match %s", id, idRe)
			}
		}
	}

	// ── executor × backend cross-check (ADR-007) ────────────────────────
	if t.Internal != nil {
		switch t.Internal.Executor {
		case "local", "qsubsge", "":
		default:
			bad("internal.executor must be local|qsubsge, got %q", t.Internal.Executor)
		}
		if t.Internal.Executor == "qsubsge" && t.Backend == BackendSGE {
			bad("internal.executor: qsubsge with backend: sge is illegal — " +
				"most SGE sites forbid nested qsub, so a submitter must run on the login node (backend: local)")
		}
	}

	// ── environment ──────────────────────────────────────
	// Only the shape is checkable here; "is it declared in
	// config/environments.yaml" needs the deployment, and is answered where a
	// provider is available (tool validate, and the unit's prepare).
	if t.Environment != "" && !idRe.MatchString(t.Environment) {
		bad("environment %q must match %s (an id declared in config/environments.yaml)", t.Environment, idRe)
	}

	// ── entry / command ─────────────────────────────────────
	// Exactly one: either a declarative argv (the common case for an app
	// server) or a script (anything with loops, conditionals or several
	// processes).
	if !external {
		switch {
		case t.Entry != "" && len(t.Command) > 0:
			bad("entry and command are mutually exclusive (entry is the script escape hatch, command the declarative one)")
		case t.Entry == "" && len(t.Command) == 0:
			bad("one of entry or command is required")
		case len(t.Command) > 0:
			validateCommand(t.Command, t.Kind, bad)
		}
	}
	if t.Entry != "" && t.Dir != "" {
		entryPath := filepath.Join(t.PackageRootDir(), filepath.FromSlash(t.EntryPath()))
		info, err := os.Stat(entryPath)
		if err != nil {
			bad("entry %q not found in tool directory", t.Entry)
		} else if !info.Mode().IsRegular() {
			bad("entry %q is not a regular file", t.Entry)
		} else if realEntry, rerr := filepath.EvalSymlinks(entryPath); rerr != nil {
			bad("entry %q: %v", t.Entry, rerr)
		} else if realRoot, rerr := filepath.EvalSymlinks(t.PackageRootDir()); rerr != nil {
			bad("package root %q: %v", t.PackageRootDir(), rerr)
		} else if !pathWithin(realEntry, realRoot) {
			bad("entry %q resolves outside the package root %q", t.Entry, t.PackageRootDir())
		}
	}

	// ── storages ────────────────────────────────────────────────────────
	declared := map[string]bool{}
	for _, s := range t.RequiresStorages {
		if s == "" {
			bad("requires_storages contains an empty id")
			continue
		}
		declared[s] = true
	}

	// A declared storage is materialized as a bind mount, so it only exists
	// inside a mount namespace. With sandbox: none the sandbox path (e.g.
	// /data/ref) is not on the host at all, so a tool that reads one fails with
	// "no such file" — pointing the author at the wrong problem. Refuse the
	// contradiction where it is written (tool-spec §9).
	if t.Sandbox == SandboxNone && len(t.RequiresStorages) > 0 {
		bad("sandbox: none with requires_storages is incompatible: declared storages are " +
			"bind-mounted into a mount namespace, which sandbox: none does not create " +
			"(use sandbox: bwrap)")
	}

	// ── interface ───────────────────────────────────────────────────────
	names := map[string]bool{}
	outEnv := map[string]bool{}
	for i, in := range t.Interface.Inputs {
		where := fmt.Sprintf("interface.inputs[%d] (%s)", i, in.Name)
		if !nameRe.MatchString(in.Name) {
			bad("%s: name must match %s", where, nameRe)
		}
		if names[in.Name] {
			bad("%s: duplicate input name", where)
		}
		names[in.Name] = true

		// A `type: path` without `select` means a directory (tool-spec §2.2).
		// Normalize it here so the picker, the flow wire check, the MCP schema
		// and submit-time validation all read the same effective contract.
		if in.Type == TypePath && in.Select == "" {
			in.Select = "directory"
			t.Interface.Inputs[i].Select = "directory"
		}

		switch in.Type {
		case TypeString, TypeBool:
		case TypeInt, TypeFloat:
			if in.Min != nil && in.Max != nil && *in.Min > *in.Max {
				bad("%s: min > max", where)
			}
		case TypeEnum:
			if len(in.Values) == 0 {
				bad("%s: type enum requires values", where)
			}
		case TypeFile, TypeDirectory, TypeDirPath:
			for _, st := range splitFrom(in.From) {
				if !declared[st] {
					bad("%s: from %q is not listed in requires_storages", where, st)
				}
			}
		case TypePath:
			if strings.TrimSpace(in.From) == "" {
				bad("%s: type path requires from", where)
			}
			for _, st := range splitFrom(in.From) {
				if !declared[st] {
					bad("%s: from %q is not listed in requires_storages", where, st)
				}
			}
			switch in.Select {
			case "", "file", "directory":
			default:
				bad("%s: select must be file|directory, got %q", where, in.Select)
			}
		default:
			bad("%s: unknown type %q", where, in.Type)
		}

		// `files` is a list of file names inside the selected directory, not a
		// second path syntax: a separator or `..` would let a manifest point at
		// something outside the directory the user chose.
		for _, f := range in.Files {
			if f == "" || f == "." || f == ".." || filepath.IsAbs(f) || strings.ContainsAny(f, `/\\`) {
				bad("%s: files entry %q must be a plain file name inside the selected directory", where, f)
			}
		}

		// A declared default must satisfy its own declaration: a default that
		// violates max/enum would otherwise only fail at submit time, pointing
		// the tool author at the wrong file.
		if in.Default != nil {
			if err := in.CheckValue(in.Default); err != nil {
				bad("%s: default: %v", where, err)
			}
		}
	}

	for i, out := range t.Interface.Outputs {
		where := fmt.Sprintf("interface.outputs[%d] (%s)", i, out.Name)
		if !nameRe.MatchString(out.Name) {
			bad("%s: name must match %s", where, nameRe)
		}
		if names[out.Name] {
			bad("%s: duplicate name (inputs and outputs share one namespace)", where)
		}
		names[out.Name] = true
		// SRCOS_OUTPUT_<NAME> uppercases and maps -→_, so foo-bar and foo_bar
		// would collide into one variable. Reject the collision at registration
		// rather than let one output silently shadow another (ADR-032).
		env := EnvNameSuffix(out.Name)
		if outEnv[env] {
			bad("%s: name collides with another output after env mapping (SRCOS_OUTPUT_%s)", where, env)
		}
		outEnv[env] = true
		switch out.Type {
		case OutFile, OutDirectory:
		default:
			bad("%s: type must be file|directory, got %q", where, out.Type)
		}
		if len(out.Provides) > 0 && out.Type != OutDirectory {
			bad("%s: provides is only meaningful for type: directory", where)
		}
	}

	// ── env ──────────────────────────────────────────────────
	// The tool's own environment preparation. The platform's own variables
	// (HOME, SRCOS_*) are set by SRCOS and may not be overridden: a tool that
	// repointed HOME would step outside its virtual home (ADR-021).
	for i, kv := range t.Env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			bad("env[%d]: want VAR=VALUE, got %q", i, kv)
			continue
		}
		if k == "HOME" || strings.HasPrefix(k, "SRCOS_") {
			bad("env[%d]: %s is reserved — the platform sets it (overriding it would break the sandbox contract)", i, k)
		}
	}

	// ── lifecycle / healthcheck ──────────────────────────────────────────
	if t.Lifecycle != nil {
		// D3: an empty lifecycle gets safe ceilings rather than running forever
		// and never restarting. Only services may declare lifecycle (tasks and
		// external are rejected above), so this is the service default. Record
		// what was defaulted so the CLI can explain it instead of being silent.
		t.lifecycleDefaults = nil
		if t.Lifecycle.Restart == "" {
			t.Lifecycle.Restart = "on-failure"
			t.lifecycleDefaults = append(t.lifecycleDefaults, "restart=on-failure")
		}
		if t.Lifecycle.MaxLifetime == "" {
			t.Lifecycle.MaxLifetime = "12h"
			t.lifecycleDefaults = append(t.lifecycleDefaults, "max_lifetime=12h")
		}
		switch t.Lifecycle.Restart {
		case "", "never", "no", "on-success", "on-failure", "on-abnormal", "on-watchdog", "on-abort", "always":
		default:
			bad("lifecycle.restart %q is not a systemd Restart= value", t.Lifecycle.Restart)
		}
		for name, raw := range map[string]string{
			"max_lifetime": t.Lifecycle.MaxLifetime,
			"idle_ttl":     t.Lifecycle.IdleTTL,
		} {
			if raw != "" && !validDuration(raw) {
				bad("lifecycle.%s %q must be a duration (e.g. 30m, 2h) or walltime", name, raw)
			}
		}
	}
	if t.Ingress != nil && t.Ingress.Healthcheck != nil {
		hc := t.Ingress.Healthcheck
		if hc.Path != "" && !pathIsAbs(hc.Path) {
			bad("ingress.healthcheck.path %q must be absolute", hc.Path)
		}
		if hc.Timeout != "" && !validDuration(hc.Timeout) {
			bad("ingress.healthcheck.timeout %q must be a positive duration", hc.Timeout)
		}
		if hc.StartupGrace != "" && !validDuration(hc.StartupGrace) {
			bad("ingress.healthcheck.startup_grace %q must be a positive duration", hc.StartupGrace)
		}
	}

	// ── templates ────────────────────────────────────────────────────────
	for name, tpl := range map[string]*InitTemplate{"workspace": t.Workspace, "home": t.Home} {
		if tpl == nil || tpl.InitFrom == "" {
			continue
		}
		if filepath.IsAbs(tpl.InitFrom) {
			bad("%s.init_from %q must be relative to the manifest directory", name, tpl.InitFrom)
			continue
		}
		clean := filepath.Clean(filepath.FromSlash(tpl.InitFrom))
		if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			bad("%s.init_from %q must stay inside the manifest directory", name, tpl.InitFrom)
			continue
		}
		if t.Dir != "" {
			src := filepath.Join(t.Dir, clean)
			info, err := os.Stat(src)
			if err != nil {
				bad("%s.init_from %q does not exist", name, tpl.InitFrom)
			} else if !info.IsDir() {
				bad("%s.init_from %q is not a directory", name, tpl.InitFrom)
			} else if realSrc, rerr := filepath.EvalSymlinks(src); rerr != nil {
				bad("%s.init_from %q: %v", name, tpl.InitFrom, rerr)
			} else if realDir, rerr := filepath.EvalSymlinks(t.Dir); rerr != nil {
				bad("%s.init_from: manifest directory: %v", name, rerr)
			} else if !pathWithin(realSrc, realDir) {
				bad("%s.init_from %q resolves outside the manifest directory", name, tpl.InitFrom)
			}
		}
	}

	// ── ro_mounts ───────────────────────────────────────────────────────
	for i, m := range t.ROMounts {
		where := fmt.Sprintf("ro_mounts[%d]", i)
		if !filepath.IsAbs(m.Host) {
			bad("%s: host must be an absolute host path, got %q", where, m.Host)
		}
		if filepath.Clean(m.Host) == "/" {
			bad("%s: host must not be / — bind the interpreter/environment prefix, never the whole host", where)
		}
		if !pathIsAbs(m.SandboxPath) {
			bad("%s: sandbox_path must be absolute, got %q", where, m.SandboxPath)
		}
		if filepath.ToSlash(filepath.Clean(m.SandboxPath)) == "/" {
			bad("%s: sandbox_path must not be / — bind the exact path, never the sandbox root", where)
		}
	}

	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("tool %s: %d problem(s):\n  - %s", t.ID, len(problems), strings.Join(problems, "\n  - "))
}

// validDuration accepts both Go duration strings ("30m", "2h") and the H:MM:SS
// walltime used by resources.
func validDuration(raw string) bool {
	if d, err := time.ParseDuration(strings.TrimSpace(raw)); err == nil {
		return d > 0
	}
	secs, err := ParseWalltime(raw)
	return err == nil && secs > 0
}

// pathWithin reports whether child is at or below parent, after both have been
// canonicalized by the caller.
func pathWithin(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func splitFrom(from string) []string {
	if strings.TrimSpace(from) == "" {
		return nil
	}
	parts := strings.Split(from, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func pathIsAbs(p string) bool { return strings.HasPrefix(p, "/") }

// isLoopbackHost reports whether a host names this machine's loopback — the only
// place an external backend may point (see ExternalSpec).
func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// ─────────────────────────────────────────────────────────────────────────
// 资源字符串解析
// ─────────────────────────────────────────────────────────────────────────

var memUnits = []struct {
	suffix string
	mult   uint64
}{
	{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40}, {"Pi", 1 << 50},
	// Decimal suffixes must be checked after the binary ones (Ki before K).
	{"K", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12}, {"P", 1e15},
	{"k", 1e3}, {"m", 1e6}, {"g", 1e9}, {"t", 1e12},
}

// ParseMemory converts "32Gi" / "512M" / "1024" into bytes.
// Binary suffixes (Ki/Mi/Gi/Ti/Pi) are powers of 1024; decimal suffixes are
// powers of 1000. A bare number is bytes.
func ParseMemory(s string) (uint64, error) {
	v := strings.TrimSpace(s)
	if v == "" {
		return 0, fmt.Errorf("empty memory value")
	}
	upper := v
	for _, u := range memUnits {
		if strings.HasSuffix(upper, u.suffix) {
			num := strings.TrimSpace(strings.TrimSuffix(upper, u.suffix))
			n, err := strconv.ParseFloat(num, 64)
			if err != nil {
				return 0, fmt.Errorf("invalid memory %q", s)
			}
			if n < 0 {
				return 0, fmt.Errorf("negative memory %q", s)
			}
			return uint64(n * float64(u.mult)), nil
		}
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid memory %q (want e.g. 32Gi, 512M, or bytes)", s)
	}
	return n, nil
}

// FormatMemory renders bytes back into the shortest exact form for systemd.
func FormatMemory(bytes uint64) string {
	if bytes == 0 {
		return "0"
	}
	for _, u := range []struct {
		suffix string
		mult   uint64
	}{{"T", 1 << 40}, {"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10}} {
		if bytes%u.mult == 0 {
			return strconv.FormatUint(bytes/u.mult, 10) + u.suffix
		}
	}
	return strconv.FormatUint(bytes, 10)
}

// ParseWalltime accepts "H:MM:SS" or "MM:SS" (tool-spec §2.1) and returns
// seconds. An empty string yields 0 with no error.
func ParseWalltime(s string) (int64, error) {
	return ParseWalltimeOrZero(s)
}

// ParseWalltimeOrZero is ParseWalltime but treats "" as 0 seconds.
func ParseWalltimeOrZero(s string) (int64, error) {
	v := strings.TrimSpace(s)
	if v == "" {
		return 0, nil
	}
	parts := strings.Split(v, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, fmt.Errorf("invalid walltime %q (want H:MM:SS or MM:SS)", s)
	}
	var secs int64
	for _, p := range parts {
		n, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("invalid walltime %q (want H:MM:SS or MM:SS)", s)
		}
		secs = secs*60 + n
	}
	return secs, nil
}

// ─────────────────────────────────────────────────────────────────────────
// command（声明式启动命令）
// ─────────────────────────────────────────────────────────────────────────

// commandVarAllowed reports whether a unit of this kind may reference ${name}.
//
// The rule is "the variables SRCOS actually injects for this kind": a service
// has a port and an instance id, a task has a job root and a task id. Checking
// it at registration turns a typo — or a kind mismatch — into a registration
// error instead of a unit that starts and dies with a confusing message.
func commandVarAllowed(kind Kind, name string) bool {
	if strings.HasPrefix(name, "SRCOS_PARAM_") {
		return true
	}
	switch name {
	case "SRCOS_WORKSPACE", "SRCOS_HOME", "HOME", "SRCOS_JOB_DIR",
		"SRCOS_USER", "SRCOS_TOOL", "SRCOS_TOOL_VERSION", "SRCOS_TOOL_DIR",
		"SRCOS_API", "SRCOS_AGENT_TOKEN_FILE":
		return true
	case "SRCOS_PORT", "SRCOS_INSTANCE_ID":
		return kind == KindService
	case "SRCOS_JOB_ROOT", "SRCOS_TASK_ID":
		return kind == KindTask
	}
	return false
}

// commandRefs lists the ${NAME} references in one argument, and reports an
// unterminated one (`${` with no `}`) — a typo that would otherwise reach the
// program as literal text.
func commandRefs(arg string) ([]string, error) {
	var refs []string
	for i := 0; i < len(arg); {
		if arg[i] != '$' || i+1 >= len(arg) || arg[i+1] != '{' {
			i++
			continue
		}
		end := strings.IndexByte(arg[i+2:], '}')
		if end < 0 {
			return nil, fmt.Errorf("unterminated ${ in %q", arg)
		}
		refs = append(refs, arg[i+2:i+2+end])
		i += 2 + end + 1
	}
	return refs, nil
}

// validateCommand checks a declared argv at registration time.
func validateCommand(cmd []string, kind Kind, bad func(string, ...any)) {
	if strings.TrimSpace(cmd[0]) == "" {
		bad("command[0] must name the program to run")
	}
	for i, arg := range cmd {
		refs, err := commandRefs(arg)
		if err != nil {
			bad("command[%d]: %v", i, err)
			continue
		}
		for _, name := range refs {
			if !commandVarAllowed(kind, name) {
				bad("command[%d]: ${%s} is not a variable SRCOS provides to a %s unit", i, name, kind)
			}
		}
	}
}

// ExpandCommand substitutes ${NAME} in a declared argv from the unit's own
// environment.
//
// A reference the environment does not carry is an error, never a silent empty
// string: an empty port would look like "the app started but is unreachable",
// which is the worst failure to debug. The environment is the single source of
// truth, so an expanded command and the process environment cannot disagree.
func ExpandCommand(cmd, env []string) ([]string, error) {
	vars := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			vars[k] = v
		}
	}
	out := make([]string, len(cmd))
	for i, arg := range cmd {
		var b strings.Builder
		for j := 0; j < len(arg); {
			if arg[j] != '$' || j+1 >= len(arg) || arg[j+1] != '{' {
				b.WriteByte(arg[j])
				j++
				continue
			}
			end := strings.IndexByte(arg[j+2:], '}')
			if end < 0 {
				return nil, fmt.Errorf("command[%d]: unterminated ${ in %q", i, arg)
			}
			name := arg[j+2 : j+2+end]
			v, ok := vars[name]
			if !ok {
				return nil, fmt.Errorf("command[%d]: ${%s} is not set for this unit", i, name)
			}
			b.WriteString(v)
			j += 2 + end + 1
		}
		out[i] = b.String()
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────────
// 内容摘要（审计线索，不是版本控制）
// ─────────────────────────────────────────────────────────────────────────

// digestSkip are names that are not part of a tool's source: version-control
// metadata, language build caches and editor/OS junk. Hashing them would make
// the digest move without the code moving.
var digestSkip = map[string]bool{
	".git": true, "node_modules": true, "__pycache__": true, ".DS_Store": true,
}

// Digest is a content hash of the tool package: manifest, scripts and templates,
// in a stable order (path + mode + content).
//
// It is an **audit clue**, not a version-control mechanism. SRCOS registers and
// references a tool directory; it does not pin, snapshot, roll back or keep
// multiple versions. The digest is recorded on instances and audit events so a
// human can see what the referenced directory contained at that moment, even
// though the bytes may change afterwards.
//
// It is deliberately **not** a signature: it proves the content matches the
// record, not that the content is trustworthy. That is the audit's external
// anchor (ADR-024), and mixing the two would overstate this one.
//
// The result is cached per directory, keyed by a stat signature (relpath +
// mode + size + mtime of every file that enters the digest). Reading every byte
// on every call made a list/detail request cost O(bytes) — 74ms for a package
// carrying a 50MiB blob, measured by BenchmarkDiscover. The cache makes the
// steady state O(files) with no content read.
//
// The trust level matches grants.yaml hot-reload: a change that leaves both size
// and mtime untouched (a restored file, or a coarse-timestamp filesystem) is not
// detected. That is acceptable for a managed, declarative asset.
func Digest(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", nil
	}
	files, err := walkDigestFiles(dir)
	if err != nil {
		digestCache.Delete(dir)
		return "", err
	}
	sig, err := statSignature(dir, files)
	if err != nil {
		digestCache.Delete(dir)
		return "", err
	}
	if e, ok := digestCache.Load(dir); ok {
		if entry, ok := e.(digestCacheEntry); ok && entry.sig == sig {
			return entry.digest, nil
		}
	}
	d, err := computeDigest(dir, files)
	if err != nil {
		return "", err
	}
	digestCache.Store(dir, digestCacheEntry{sig: sig, digest: d})
	return d, nil
}

// digestCacheEntry is one directory's cached digest and the stat signature it
// was computed from.
type digestCacheEntry struct {
	sig    string
	digest string
}

// digestCache is keyed by tool directory. The key set is bounded by the number
// of tools, so there is no eviction.
var digestCache sync.Map // dir -> digestCacheEntry

// walkDigestFiles returns, in sorted order, the files that enter a digest.
//
// The same walk feeds both the stat signature and the content digest, so the
// two always cover exactly the same set — otherwise a change could fail to
// invalidate one of them.
func walkDigestFiles(dir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != dir && digestSkip[name] {
				return filepath.SkipDir
			}
			return nil
		}
		if digestSkip[name] || strings.HasSuffix(name, ".pyc") {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

// statSignature fingerprints a package without reading a single byte: relpath,
// mode, size and mtime for every file that enters the digest. A content change
// moves mtime (and usually size); chmod moves mode; adding or removing a file
// changes the list.
func statSignature(dir string, files []string) (string, error) {
	h := sha256.New()
	for _, path := range files {
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return "", err
		}
		info, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s\x00%o\x00%d\x00%d\x00", rel, info.Mode().Perm(), info.Size(), info.ModTime().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// computeDigest is the content hash: path + mode + bytes, in the order
// walkDigestFiles returns.
func computeDigest(dir string, files []string) (string, error) {
	h := sha256.New()
	for _, path := range files {
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return "", err
		}
		info, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s\x00%o\x00", rel, info.Mode().Perm())
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		h.Write(data)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ShortDigest renders a digest for humans (logs, tables); the full value stays
// in the record.
func ShortDigest(d string) string {
	if len(d) <= 12 {
		return d
	}
	return d[:12]
}

// ShortDigestOrDash is ShortDigest with a placeholder for a tool whose package
// was not loaded from disk (a test fixture), so a table stays aligned.
func (t *Tool) ShortDigestOrDash() string {
	if t.Digest == "" {
		return "-"
	}
	return ShortDigest(t.Digest)
}

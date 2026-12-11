//go:build linux

package runtime

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// These tests cover the parts of the Linux ownership check that are pure data:
// the /proc/net/tcp{,6} table, the inode → fd → pid mapping, the pid tree and
// the cgroup membership rule. They run against a synthetic /proc tree, so they
// do not depend on the host's systemd, its process table, or on a foreign
// process being present.

const procNetHeader = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"

func procNetRow(localAddr, remAddr, state string, inode uint64) string {
	return fmt.Sprintf("   0: %s %s %s 00000000:00000000 00:00000000 00000000  1000        0 %d 1 0000000000000000 0 0 0 0 0\n",
		localAddr, remAddr, state, inode)
}

func TestParseProcNetTCPPicksListenersOnServiceAddresses(t *testing.T) {
	table := procNetHeader +
		procNetRow("0100007F:1F90", "00000000:0000", "0A", 111) + // 127.0.0.1:8080 LISTEN
		procNetRow("00000000:1F90", "00000000:0000", "0A", 222) + // 0.0.0.0:8080 LISTEN
		procNetRow("0200007F:1F90", "00000000:0000", "0A", 333) + // 127.0.0.2:8080 — not the endpoint the proxy dials
		procNetRow("0100007F:0050", "00000000:0000", "0A", 444) + // another port
		procNetRow("0100007F:1F90", "0100007F:9999", "01", 555) + // established, not a listener
		procNetRow("0500000A:1F90", "00000000:0000", "0A", 666) // 10.0.0.5, not loopback

	got, err := parseProcNetTCP(strings.NewReader(table), 8080)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []uint64{111, 222}) {
		t.Fatalf("inodes = %v, want [111 222]", got)
	}
}

func TestParseProcNetTCPAcceptsIPv6AndV4MappedAddresses(t *testing.T) {
	table := procNetHeader +
		procNetRow("00000000000000000000000001000000:1F90", "00000000000000000000000000000000:0000", "0A", 11) + // ::1
		procNetRow("00000000000000000000000000000000:1F90", "00000000000000000000000000000000:0000", "0A", 22) + // ::
		procNetRow("0000000000000000FFFF00000100007F:1F90", "00000000000000000000000000000000:0000", "0A", 33) + // ::ffff:127.0.0.1
		procNetRow("00000000000000000000000002000000:1F90", "00000000000000000000000000000000:0000", "0A", 44) // ::2 — not ours

	got, err := parseProcNetTCP(strings.NewReader(table), 8080)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []uint64{11, 22, 33}) {
		t.Fatalf("inodes = %v, want [11 22 33]", got)
	}
}

func TestListeningInodesReadsBothTables(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "net"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(root, "net", name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("tcp", procNetHeader+procNetRow("0100007F:1F90", "00000000:0000", "0A", 111))
	write("tcp6", procNetHeader+procNetRow("00000000000000000000000001000000:1F90", "00000000000000000000000000000000:0000", "0A", 222))

	got, err := listeningInodesIn(root, 8080)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []uint64{111, 222}) {
		t.Fatalf("inodes = %v, want [111 222]", got)
	}
}

// buildProc writes a synthetic /proc tree: each pid may hold socket links and
// one cgroup line.
type procTree struct {
	t    *testing.T
	root string
}

func newProcTree(t *testing.T) *procTree {
	t.Helper()
	return &procTree{t: t, root: t.TempDir()}
}

func (p *procTree) dir(parts ...string) string {
	p.t.Helper()
	dir := filepath.Join(append([]string{p.root}, parts...)...)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		p.t.Fatal(err)
	}
	return dir
}

// socket gives pid an fd whose link target is socket:[inode].
func (p *procTree) socket(pid int, inode uint64) {
	p.t.Helper()
	fdDir := p.dir(fmt.Sprintf("%d", pid), "fd")
	if err := os.Symlink(socketLink(inode), filepath.Join(fdDir, fmt.Sprintf("%d", inode%1000))); err != nil {
		p.t.Fatal(err)
	}
}

func (p *procTree) children(pid int, kids string) {
	p.t.Helper()
	dir := p.dir(fmt.Sprintf("%d", pid), "task", fmt.Sprintf("%d", pid))
	if err := os.WriteFile(filepath.Join(dir, "children"), []byte(kids), 0o644); err != nil {
		p.t.Fatal(err)
	}
}

func (p *procTree) stat(pid, ppid int) {
	p.t.Helper()
	data := fmt.Sprintf("%d (proc name with ) paren) S %d 0 0 0 -1 4194560\n", pid, ppid)
	if err := os.WriteFile(filepath.Join(p.dir(fmt.Sprintf("%d", pid)), "stat"), []byte(data), 0o644); err != nil {
		p.t.Fatal(err)
	}
}

func (p *procTree) cgroup(pid int, path string) {
	p.t.Helper()
	if err := os.WriteFile(filepath.Join(p.dir(fmt.Sprintf("%d", pid)), "cgroup"), []byte("0::"+path+"\n"), 0o644); err != nil {
		p.t.Fatal(err)
	}
}

func TestSocketOwnersMapsInodesToPids(t *testing.T) {
	p := newProcTree(t)
	p.socket(100, 42)
	p.socket(100, 43)
	p.socket(200, 44)

	pids, unattributed, err := socketOwnersIn(p.root, []uint64{42, 44, 99})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(pids, []int{100, 200}) {
		t.Fatalf("pids = %v, want [100 200]", pids)
	}
	// 99 belongs to nobody in this tree: the caller must treat that as "cannot
	// attribute", not as "not listening".
	if !reflect.DeepEqual(unattributed, []uint64{99}) {
		t.Fatalf("unattributed = %v, want [99]", unattributed)
	}
}

func TestProcessTreeIncludesRecursiveDescendants(t *testing.T) {
	p := newProcTree(t)
	p.children(100, "200")
	p.children(200, "300")
	p.children(300, "")

	got, err := processTreeIn(p.root, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []int{100, 200, 300}) {
		t.Fatalf("tree = %v, want [100 200 300]", got)
	}
}

// Kernels without CONFIG_PROC_CHILDREN have no task/*/children; the ppid in
// stat is the fallback. The comm field can contain parentheses, so the parse
// has to start after the last one.
func TestChildPidsFallsBackToStatParent(t *testing.T) {
	p := newProcTree(t)
	p.stat(100, 1)
	p.stat(300, 100)
	p.stat(400, 100)
	p.stat(500, 1)

	got := childPidsIn(p.root, 100)
	if !reflect.DeepEqual(got, []int{300, 400}) {
		t.Fatalf("children = %v, want [300 400]", got)
	}
}

func TestUnitPidsMergeMainPIDTreeAndCgroup(t *testing.T) {
	p := newProcTree(t)
	unit := "/user.slice/user-1000.slice/user@1000.service/app.slice/srcos-alice-web-svc.service"
	p.children(400, "401 402") // MainPID and its children
	p.children(401, "")
	p.cgroup(400, unit)
	p.cgroup(401, unit)
	p.cgroup(500, "/user.slice/user-1000.slice/user@1000.service/app.slice/srcos-alice-web-svc.service/sidecar")
	p.cgroup(600, "/user.slice/user-1000.slice/user@1000.service/app.slice/other.service")

	pids, err := unitPidsFrom(p.root, "400", unit)
	if err != nil {
		t.Fatal(err)
	}
	want := []int{400, 401, 402, 500}
	if !reflect.DeepEqual(pids, want) {
		t.Fatalf("unit pids = %v, want %v", pids, want)
	}
}

// A dead unit reports MainPID=0 and an empty cgroup; the result is empty, which
// the caller turns into a failed start rather than into "no listeners to check".
func TestUnitPidsFromADeadUnitIsEmpty(t *testing.T) {
	p := newProcTree(t)
	pids, err := unitPidsFrom(p.root, "0", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(pids) != 0 {
		t.Fatalf("a dead unit has no pids, got %v", pids)
	}
}

// A readable-but-empty children file means "this process has no children". It
// must not trigger the full /proc ppid scan; doing that for every leaf would
// make one ownership check O(processes²).
func TestChildPidsDoesNotFallBackOnAnEmptyChildrenFile(t *testing.T) {
	p := newProcTree(t)
	p.children(100, "")
	p.stat(300, 100) // would be found by the ppid fallback
	if got := childPidsIn(p.root, 100); len(got) != 0 {
		t.Fatalf("an empty children file was overridden by the ppid fallback: %v", got)
	}
}

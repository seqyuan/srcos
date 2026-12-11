//go:build linux

package runtime

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// The Linux half of the listener ownership check (see portowner.go): /proc is
// the only unprivileged way to answer "who is listening on this port?", and it
// answers in two steps — /proc/net/tcp{,6} gives the LISTEN socket's inode, and
// /proc/<pid>/fd holds ``socket:[<inode>]`` links for the process holding it.
//
// Services always run in the host network namespace (tool.Validate rejects
// `network: none` for kind: service), so the host's /proc/net/tcp is the right
// table even when the service itself runs inside bwrap.
//
// Every reader takes the /proc root as an argument so the attribution logic can
// be tested against a synthetic tree (procRoot in the tests); nothing here
// spawns a process except systemctl, which is inherent to the question "what is
// in this unit?".

const procFS = "/proc"

func portOwnerDepsForHost() (portOwnerDeps, bool) {
	return portOwnerDeps{
		listeners: func(port int) ([]uint64, error) { return listeningInodesIn(procFS, port) },
		owners:    func(inodes []uint64) ([]int, []uint64, error) { return socketOwnersIn(procFS, inodes) },
		tree:      func(pid int) ([]int, error) { return processTreeIn(procFS, pid) },
		unitPids:  systemdUnitPids,
	}, true
}

// listeningInodesIn returns the socket inodes LISTENing on port on an address a
// SRCOS service could have bound.
func listeningInodesIn(procRoot string, port int) ([]uint64, error) {
	var inodes []uint64
	for _, name := range []string{"net/tcp", "net/tcp6"} {
		path := filepath.Join(procRoot, name)
		f, err := os.Open(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue // IPv6 disabled on this host
			}
			return nil, err
		}
		got, perr := parseProcNetTCP(f, port)
		f.Close()
		if perr != nil {
			return nil, fmt.Errorf("%s: %v", path, perr)
		}
		inodes = append(inodes, got...)
	}
	return inodes, nil
}

// parseProcNetTCP pulls the inodes of the LISTEN sockets for port out of one
// /proc/net/tcp{,6} table.
//
// The format is whitespace-separated:
//
//	sl  local_address rem_address   st tx_queue:rx_queue tr:tm->when retrnsmt uid timeout inode
//	0:  0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000  0 12345 1 ...
//
// Field 3 is the TCP state (0A = LISTEN), field 9 the socket inode.
func parseProcNetTCP(r io.Reader, port int) ([]uint64, error) {
	var out []uint64
	sc := bufio.NewScanner(r)
	first := true
	for sc.Scan() {
		if first {
			first = false // header row
			continue
		}
		fields := strings.Fields(sc.Text())
		if len(fields) < 10 {
			continue
		}
		if fields[3] != "0A" {
			continue // not a listener
		}
		serviceBind, p, ok := parseProcNetAddr(fields[1])
		if !ok || p != port {
			continue
		}
		if !serviceBind {
			continue // bound to something else (a specific non-loopback address)
		}
		inode, err := strconv.ParseUint(fields[9], 10, 64)
		if err != nil || inode == 0 {
			continue // TIME_WAIT and friends have no inode
		}
		out = append(out, inode)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// parseProcNetAddr decodes the "ADDR:PORT" column and reports whether the
// address is one a SRCOS service may listen on.
func parseProcNetAddr(s string) (serviceBind bool, port int, ok bool) {
	at := strings.LastIndexByte(s, ':')
	if at < 0 {
		return false, 0, false
	}
	p, err := strconv.ParseUint(s[at+1:], 16, 16)
	if err != nil {
		return false, 0, false
	}
	return isServiceBindHex(s[:at]), int(p), true
}

// isServiceBindHex reports whether a /proc/net/tcp{,6} address is loopback or
// the wildcard:
//
//	127.0.0.1, 0.0.0.0, ::1, ::, and the v4-mapped spellings of 127.0.0.1 and
//	0.0.0.0.
//
// Two byte orders are accepted on purpose: the kernel prints each 32-bit word
// in *host* order (little-endian on amd64/arm64), but the set of addresses we
// accept is four fixed values, and guessing the endianness wrong must not turn
// a live service into a rejected one. The fallback cannot manufacture a false
// positive that matters: it would have to decode to 127.0.0.1 in the wrong
// order, i.e. an address (1.0.0.127) that cannot be bound on this host at all.
func isServiceBindHex(hexAddr string) bool {
	raw, err := hex.DecodeString(hexAddr)
	if err != nil || (len(raw) != net.IPv4len && len(raw) != net.IPv6len) {
		return false
	}
	for _, order := range [][]byte{reverseWords(raw, 4), raw} {
		if isServiceBindIP(net.IP(order)) {
			return true
		}
	}
	return false
}

// reverseWords flips each size-byte group and returns the result.
func reverseWords(b []byte, size int) []byte {
	out := make([]byte, len(b))
	copy(out, b)
	for i := 0; i+size <= len(out); i += size {
		for j, k := i, i+size-1; j < k; j, k = j+1, k-1 {
			out[j], out[k] = out[k], out[j]
		}
	}
	return out
}

func isServiceBindIP(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		return v4.Equal(net.IPv4zero) || v4.Equal(net.IPv4(127, 0, 0, 1))
	}
	return ip.Equal(net.IPv6unspecified) || ip.Equal(net.IPv6loopback)
}

// socketOwnersIn maps socket inodes to the pids holding them, by reading every
// <procRoot>/<pid>/fd for a “socket:[<inode>]“ link.
//
// Fds of other users' processes are not readable here; those inodes come back
// as unattributed and the caller fails the start rather than guessing.
func socketOwnersIn(procRoot string, inodes []uint64) ([]int, []uint64, error) {
	want := make(map[string]uint64, len(inodes))
	for _, ino := range inodes {
		want[socketLink(ino)] = ino
	}
	seenPids := map[int]bool{}
	found := map[string]bool{}
	var pids []int

	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		fdDir := filepath.Join(procRoot, e.Name(), "fd")
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue // exited between readdir and open, or not ours
		}
		hit := false
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
			if err != nil {
				continue
			}
			if _, ok := want[target]; ok {
				found[target] = true
				hit = true
			}
		}
		if hit && !seenPids[pid] {
			seenPids[pid] = true
			pids = append(pids, pid)
		}
	}

	var unattributed []uint64
	for link, ino := range want {
		if !found[link] {
			unattributed = append(unattributed, ino)
		}
	}
	sort.Slice(unattributed, func(i, j int) bool { return unattributed[i] < unattributed[j] })
	sort.Ints(pids)
	return pids, unattributed, nil
}

func socketLink(inode uint64) string {
	return "socket:[" + strconv.FormatUint(inode, 10) + "]"
}

// processTreeIn returns pid and its recursive descendants.
//
// <procRoot>/<pid>/task/<tid>/children is the cheap source, but it is per
// *thread*, so every thread's list is read: a process whose worker thread
// forked a child is a parent too. When the file is unavailable, the ppid field
// in <procRoot>/<pid>/stat is used as a fallback.
func processTreeIn(procRoot string, pid int) ([]int, error) {
	if pid <= 0 {
		return nil, nil
	}
	seen := map[int]bool{pid: true}
	queue := []int{pid}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range childPidsIn(procRoot, cur) {
			if seen[child] {
				continue
			}
			seen[child] = true
			queue = append(queue, child)
		}
	}
	out := make([]int, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Ints(out)
	return out, nil
}

// childPidsIn returns the direct children of pid.
func childPidsIn(procRoot string, pid int) []int {
	found := map[int]bool{}
	readable := false
	taskDir := filepath.Join(procRoot, strconv.Itoa(pid), "task")
	tasks, err := os.ReadDir(taskDir)
	if err == nil {
		for _, task := range tasks {
			data, err := os.ReadFile(filepath.Join(taskDir, task.Name(), "children"))
			if err != nil {
				continue
			}
			readable = true
			for _, f := range strings.Fields(string(data)) {
				if child, err := strconv.Atoi(f); err == nil && child > 0 {
					found[child] = true
				}
			}
		}
	}
	if !readable {
		// Fallback for kernels without CONFIG_PROC_CHILDREN: ask every process
		// for its ppid. Slower, and only reached when no children file could be
		// read at all — an empty children file is a real "no children", not a
		// reason to scan /proc again for every leaf.
		if entries, err := os.ReadDir(procRoot); err == nil {
			for _, e := range entries {
				child, err := strconv.Atoi(e.Name())
				if err != nil || child <= 0 {
					continue
				}
				if ppid, ok := parentPidIn(procRoot, child); ok && ppid == pid {
					found[child] = true
				}
			}
		}
	}
	out := make([]int, 0, len(found))
	for child := range found {
		out = append(out, child)
	}
	sort.Ints(out)
	return out
}

// parentPidIn reads the ppid field from <procRoot>/<pid>/stat. The command name
// is parenthesised and may contain spaces and parentheses, so parsing starts
// after the *last* ')'.
func parentPidIn(procRoot string, pid int) (int, bool) {
	data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, false
	}
	s := string(data)
	end := strings.LastIndexByte(s, ')')
	if end < 0 || end+1 >= len(s) {
		return 0, false
	}
	fields := strings.Fields(s[end+1:])
	// After "comm)" comes state, then ppid.
	if len(fields) < 2 {
		return 0, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, false
	}
	return ppid, true
}

// systemdUnitPids resolves a user unit to its processes: MainPID, every pid in
// the unit's cgroup, and MainPID's descendants.
//
// The cgroup scan matters because a unit's workload is not necessarily the
// MainPID's tree: a launcher may exit and leave the real server in the same
// cgroup, and systemd may also restart the service (a new MainPID) between the
// start and this check.
func systemdUnitPids(unit string) ([]int, error) {
	unit = strings.TrimSpace(unit)
	if unit == "" {
		return nil, fmt.Errorf("empty unit name")
	}
	mainPID, err := systemctlValue("MainPID", unit)
	if err != nil {
		return nil, err
	}
	controlGroup, err := systemctlValue("ControlGroup", unit)
	if err != nil {
		return nil, err
	}
	return unitPidsFrom(procFS, mainPID, controlGroup)
}

// unitPidsFrom is the injected core of systemdUnitPids: the two values systemd
// reports, resolved against one /proc tree.
func unitPidsFrom(procRoot, mainPID, controlGroup string) ([]int, error) {
	set := map[int]bool{}
	if pid, err := strconv.Atoi(strings.TrimSpace(mainPID)); err == nil && pid > 0 {
		// MainPID and its descendants, even when the cgroup scan is unavailable.
		set[pid] = true
		if pids, err := processTreeIn(procRoot, pid); err == nil {
			for _, p := range pids {
				set[p] = true
			}
		}
	}
	if cg := strings.TrimSpace(controlGroup); cg != "" {
		if pids, err := pidsInCgroupIn(procRoot, cg); err == nil {
			for _, p := range pids {
				set[p] = true
			}
		}
	}
	out := make([]int, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Ints(out)
	return out, nil
}

func systemctlValue(prop, unit string) (string, error) {
	out, err := exec.Command("systemctl", "--user", "show", "-p", prop, "--value", unit).Output()
	if err != nil {
		return "", fmt.Errorf("systemctl --user show -p %s --value %s: %v", prop, unit, err)
	}
	// `--value` prints "0" / "" for a dead unit rather than failing, which the
	// caller turns into "no process" below.
	return strings.TrimSpace(string(out)), nil
}

// pidsInCgroupIn returns every process whose cgroup is cgroupPath or a
// descendant of it.
func pidsInCgroupIn(procRoot, cgroupPath string) ([]int, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}
	cg := strings.TrimSuffix(cgroupPath, "/")
	var pids []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		data, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "cgroup"))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			// "hierarchy-ID:controller-list:cgroup-path" (v1) or "0::<path>" (v2).
			i := strings.LastIndexByte(line, ':')
			if i < 0 {
				continue
			}
			path := strings.TrimSpace(line[i+1:])
			if path == "" {
				continue
			}
			if path == cg || strings.HasPrefix(path, cg+"/") {
				pids = append(pids, pid)
				break
			}
		}
	}
	sort.Ints(pids)
	return pids, nil
}

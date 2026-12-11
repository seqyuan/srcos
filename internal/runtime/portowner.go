package runtime

import (
	"fmt"
	"sort"
)

// This file closes the startup half of the port pool's bind→close window.
//
// Pool.Acquire probes a candidate by binding it and closing it again, because
// the instance's own process has to bind that exact port. Between the close and
// the service's bind the port is free, so another process of the same OS user
// can take it. The healthcheck cannot tell the difference — it only asks "does
// something answer on this port?" — and the gateway would then forward this
// instance's /proxy traffic to the squatter. The gateway is the same origin as
// the proxied response, so that is session hijacking, not just a collision.
//
// The check therefore happens at the last possible moment before the route is
// published: enumerate every LISTEN socket on the port, map each socket to the
// process holding it, and require that every one of those processes belongs to
// this instance (its own child, the systemd unit's cgroup, or a descendant of
// either). Anything else fails the start: the unit is stopped, the port is
// released and no route is published.
//
// What this does NOT solve: a listener added *after* the check. SO_REUSEPORT
// lets a second process attach to a port that is already being served, and the
// kernel then load-balances between them. A start-time check cannot see that;
// closing that window needs socket activation (passing the listening socket to
// the unit), which the tool contract deliberately does not have. The comment on
// Pool.Acquire and this one must stay honest about the boundary.
//
// The platform-specific half lives in portowner_linux.go (real /proc parsing)
// and portowner_other.go (no way to attribute a socket, so the check is
// skipped). Everything here is dependency-injected so the attribution logic can
// be tested without a real systemd or a real foreign process.

// portOwnerDeps is the platform half of the ownership check.
type portOwnerDeps struct {
	// listeners returns the socket inodes of every LISTEN socket for port on a
	// loopback or wildcard address (127.0.0.1, 0.0.0.0, ::1, :: and the
	// v4-mapped spellings).
	listeners func(port int) ([]uint64, error)
	// owners maps socket inodes to the pids holding them. unattributed counts
	// the inodes no inspectable process claimed — a listener we cannot attribute
	// is a listener we cannot allow, so the caller fails on a non-zero count.
	owners func(inodes []uint64) (pids []int, unattributed []uint64, err error)
	// tree returns pid and its recursive descendants.
	tree func(pid int) ([]int, error)
	// unitPids returns every process of a user systemd unit: its MainPID, the
	// pids in the unit's cgroup, and MainPID's descendants.
	unitPids func(unit string) ([]int, error)
}

// verifyListeningOwners proves that every process listening on port belongs to
// this instance. It returns nil when the platform cannot answer (non-Linux),
// and an error otherwise — including "there is no listener at all", which after
// a successful healthcheck means the service went away again.
func verifyListeningOwners(inst *Instance, h Handle, port int) error {
	deps, ok := portOwnerDepsForHost()
	if !ok {
		return nil
	}
	return checkListeningOwners(inst, h, port, deps)
}

// checkListeningOwners is the injectable core of verifyListeningOwners.
func checkListeningOwners(inst *Instance, h Handle, port int, deps portOwnerDeps) error {
	inodes, err := deps.listeners(port)
	if err != nil {
		return fmt.Errorf("inspect the listener on port %d: %v", port, err)
	}
	if len(inodes) == 0 {
		// The healthcheck passed moments ago, so the port *was* served. A port
		// with no listener now is a service that died in between; publishing a
		// route to it would only turn a clear failure into a 502 later.
		return fmt.Errorf("port %d has no listener after the healthcheck", port)
	}
	pids, unattributed, err := deps.owners(inodes)
	if err != nil {
		return fmt.Errorf("inspect the listener on port %d: %v", port, err)
	}
	if len(unattributed) > 0 {
		// A LISTEN socket that no process we can inspect holds: either it is
		// already gone or it belongs to someone we may not look at. Neither is
		// evidence in favour of this instance.
		return fmt.Errorf("port %d is served by a listener this process cannot attribute (socket inode %d)",
			port, unattributed[0])
	}
	allowed, err := instancePids(inst, h, deps)
	if err != nil {
		return err
	}
	sort.Ints(pids)
	for _, pid := range pids {
		if !allowed[pid] {
			return fmt.Errorf("port %d is served by pid %d outside this instance", port, pid)
		}
	}
	return nil
}

// instancePids is the set of processes this instance is allowed to be serving
// from.
//
// Two shapes exist, and the handle is what tells them apart: a backend that
// started a plain child (degraded mode) reports its pid, while a systemd unit
// reports (0, 0) and is attributed through its unit name.
func instancePids(inst *Instance, h Handle, deps portOwnerDeps) (map[int]bool, error) {
	if pr, ok := h.(PidReporter); ok {
		if pid, _ := pr.ChildPID(); pid > 0 {
			set, err := treeSet(deps.tree, pid)
			if err != nil {
				return nil, fmt.Errorf("inspect the process tree of the instance (pid %d): %v", pid, err)
			}
			return set, nil
		}
	}
	unit := ""
	if inst != nil {
		unit = inst.UnitName
		if unit == "" {
			unit = inst.BackendRef
		}
	}
	if unit == "" {
		return nil, fmt.Errorf("cannot determine the process set of the instance, so the listener on its port cannot be attributed")
	}
	if deps.unitPids == nil {
		return nil, fmt.Errorf("cannot determine the process set of unit %s on this platform", unit)
	}
	pids, err := deps.unitPids(unit)
	if err != nil {
		return nil, fmt.Errorf("inspect unit %s: %v", unit, err)
	}
	set := make(map[int]bool, len(pids)+1)
	for _, pid := range pids {
		if pid > 0 {
			set[pid] = true
		}
	}
	if len(set) == 0 {
		// systemd knows the unit but has no process for it: it is dying or
		// already dead, and no listener can be attributed to it.
		return nil, fmt.Errorf("unit %s has no live process, so the listener on its port cannot be attributed", unit)
	}
	return set, nil
}

func treeSet(tree func(int) ([]int, error), pid int) (map[int]bool, error) {
	pids, err := tree(pid)
	if err != nil {
		return nil, err
	}
	set := make(map[int]bool, len(pids)+1)
	set[pid] = true
	for _, p := range pids {
		if p > 0 {
			set[p] = true
		}
	}
	return set, nil
}

package runtime

import (
	"context"
	"strings"
	"testing"

	"github.com/seqyuan/srcos/internal/route"
)

// pidHandle is an instance process SRCOS started directly (the degraded path):
// it reports a pid, so its process tree is what the listener must belong to.
type pidHandle struct {
	pid int
}

func (h *pidHandle) Ref() string                     { return "pid" }
func (h *pidHandle) Wait(context.Context) ExitStatus { return ExitStatus{} }
func (h *pidHandle) Stop(context.Context) error      { return nil }
func (h *pidHandle) Alive() bool                     { return true }
func (h *pidHandle) Endpoint() (route.Target, bool)  { return route.Target{}, false }
func (h *pidHandle) WantEndpoint() bool              { return false }
func (h *pidHandle) Command() []string               { return []string{"sleep"} }
func (h *pidHandle) Limiter() string                 { return "test" }
func (h *pidHandle) ChildPID() (int, uint64)         { return h.pid, 1 }

// unitHandle is a service owned by a systemd unit: it reports no pid, so
// attribution goes through the unit name.
type unitHandle struct{}

func (h *unitHandle) Ref() string                     { return "srcos-unit" }
func (h *unitHandle) Wait(context.Context) ExitStatus { return ExitStatus{} }
func (h *unitHandle) Stop(context.Context) error      { return nil }
func (h *unitHandle) Alive() bool                     { return true }
func (h *unitHandle) Endpoint() (route.Target, bool)  { return route.Target{}, false }
func (h *unitHandle) WantEndpoint() bool              { return false }
func (h *unitHandle) Command() []string               { return []string{"web"} }
func (h *unitHandle) Limiter() string                 { return "systemd-run" }
func (h *unitHandle) ChildPID() (int, uint64)         { return 0, 0 }

func ownerDeps(port int, inodes []uint64, pids []int, unattributed []uint64) portOwnerDeps {
	return portOwnerDeps{
		listeners: func(p int) ([]uint64, error) {
			if p != port {
				return nil, nil
			}
			return inodes, nil
		},
		owners: func([]uint64) ([]int, []uint64, error) { return pids, unattributed, nil },
		tree: func(pid int) ([]int, error) {
			// 100 -> {100, 101}; everything else is a leaf.
			if pid == 100 {
				return []int{100, 101}, nil
			}
			return []int{pid}, nil
		},
		unitPids: func(unit string) ([]int, error) {
			if unit == "" {
				return nil, nil
			}
			return []int{200, 201}, nil
		},
	}
}

func TestCheckListeningOwnersAcceptsTheInstancesOwnChild(t *testing.T) {
	inst := &Instance{ID: "alice-web-svc"}
	if err := checkListeningOwners(inst, &pidHandle{pid: 100}, 24000, ownerDeps(24000, []uint64{7}, []int{101}, nil)); err != nil {
		t.Fatalf("a descendant of the instance's own child was rejected: %v", err)
	}
}

// The attack this check exists for: the port was taken after Acquire's probe by
// a process the instance did not start, and the healthcheck answers from it.
func TestCheckListeningOwnersRejectsAForeignListener(t *testing.T) {
	inst := &Instance{ID: "alice-web-svc"}
	err := checkListeningOwners(inst, &pidHandle{pid: 100}, 24000, ownerDeps(24000, []uint64{7}, []int{999}, nil))
	if err == nil {
		t.Fatal("a listener from outside the instance was accepted")
	}
	if !strings.Contains(err.Error(), "port 24000 is served by pid 999 outside this instance") {
		t.Fatalf("the error must name the port and the pid: %v", err)
	}
}

func TestCheckListeningOwnersRejectsAnUnattributedListener(t *testing.T) {
	inst := &Instance{ID: "alice-web-svc"}
	err := checkListeningOwners(inst, &pidHandle{pid: 100}, 24000, ownerDeps(24000, []uint64{7}, nil, []uint64{7}))
	if err == nil || !strings.Contains(err.Error(), "cannot attribute") {
		t.Fatalf("an unattributable listener must fail the start, got %v", err)
	}
}

func TestCheckListeningOwnersRequiresAListener(t *testing.T) {
	inst := &Instance{ID: "alice-web-svc"}
	err := checkListeningOwners(inst, &pidHandle{pid: 100}, 24000, ownerDeps(24000, nil, nil, nil))
	if err == nil || !strings.Contains(err.Error(), "no listener") {
		t.Fatalf("a port that nobody serves must fail the start, got %v", err)
	}
}

// A systemd unit reports no pid; the unit's cgroup members are the instance.
func TestCheckListeningOwnersUsesTheUnitsProcessSet(t *testing.T) {
	inst := &Instance{ID: "alice-web-svc", UnitName: "srcos-alice-web-svc"}
	if err := checkListeningOwners(inst, &unitHandle{}, 24000, ownerDeps(24000, []uint64{7}, []int{201}, nil)); err != nil {
		t.Fatalf("a process inside the instance's unit was rejected: %v", err)
	}
	err := checkListeningOwners(inst, &unitHandle{}, 24000, ownerDeps(24000, []uint64{7}, []int{999}, nil))
	if err == nil || !strings.Contains(err.Error(), "outside this instance") {
		t.Fatalf("a process outside the unit must fail the start, got %v", err)
	}
}

// If the process set cannot be established at all, the start fails closed: a
// check that cannot say "mine" must not say "fine".
func TestCheckListeningOwnersFailsClosedWithoutAProcessSet(t *testing.T) {
	inst := &Instance{ID: "alice-web-svc"}
	handle := &pidHandle{pid: 0} // no pid and no unit name
	err := checkListeningOwners(inst, handle, 24000, ownerDeps(24000, []uint64{7}, []int{7}, nil))
	if err == nil || !strings.Contains(err.Error(), "cannot determine the process set") {
		t.Fatalf("an unattributable instance must fail the start, got %v", err)
	}
}

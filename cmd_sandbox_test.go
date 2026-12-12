package main

import (
	"strings"
	"testing"

	"github.com/seqyuan/srcos/internal/sandbox"
	"github.com/seqyuan/srcos/internal/tool"
)

// sandboxStatus is what `srcos tool validate` and `srcos doctor` tell an
// operator about a tool's declared sandbox. It must never answer with a
// hard-coded verdict for a sandbox the runtime actually materializes: apptainer
// was reported as "not implemented yet (Phase 6)" for weeks after it shipped and
// was verified on a real SGE cluster, so a correct run looked like a broken tool.
func TestSandboxStatusNeverClaimsAKnownSandboxIsMissing(t *testing.T) {
	for _, s := range []tool.Sandbox{tool.SandboxNone, tool.SandboxBwrap, tool.SandboxApptainer} {
		tl := &tool.Tool{Sandbox: s, Image: "/share/img/x.sif"}
		_, _, why := sandboxStatus(tl)
		for _, stale := range []string{"not implemented", "Phase 6"} {
			if strings.Contains(why, stale) {
				t.Errorf("sandbox %s still reports %q: %q", s, stale, why)
			}
		}
	}
}

// apptainer without an image is a tool.yaml mistake, and the message must point
// at the fix rather than at the host.
func TestApptainerWithoutImageIsAToolError(t *testing.T) {
	_, ok, why := sandboxStatus(&tool.Tool{Sandbox: tool.SandboxApptainer})
	if ok {
		t.Fatal("apptainer without image must not be reported usable")
	}
	if !strings.Contains(why, "image") || !strings.Contains(why, "srcos image pull") {
		t.Errorf("the message must name the field and the fix, got %q", why)
	}
}

// With an image, the answer comes from the real probe (which checks that the
// binary looks like a container runtime, not merely that it exits 0).
func TestApptainerWithImageAsksTheProbe(t *testing.T) {
	restore := sandbox.SetApptainerProbeForTest(func() (string, bool, string) {
		return "/opt/bin/apptainer", true, ""
	})
	defer restore()
	path, ok, why := sandboxStatus(&tool.Tool{Sandbox: tool.SandboxApptainer, Image: "/share/img/x.sif"})
	if !ok || path != "/opt/bin/apptainer" {
		t.Fatalf("probe result was not used: path=%q ok=%v why=%q", path, ok, why)
	}
}

func TestUnknownSandboxIsNamed(t *testing.T) {
	_, ok, why := sandboxStatus(&tool.Tool{Sandbox: "docker"})
	if ok || !strings.Contains(why, "docker") {
		t.Fatalf("unknown sandbox must be reported by name: ok=%v why=%q", ok, why)
	}
}

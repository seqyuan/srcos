//go:build !linux

package runtime

// portOwnerDepsForHost reports that this platform has no way to attribute a
// LISTEN socket to the process holding it. The listener ownership check is
// skipped here, and with it the startup hardening it provides (see
// portowner.go): a service that squats a pooled port between Acquire's probe
// and the instance's own bind is not detected on this platform.
//
// SRCOS is deployed on Linux (systemd/bwrap), so this is portability, not a
// supported security posture. Do not replace it with a check that always
// succeeds on Linux: the failure mode that creates is exactly the silent
// pass-through the check exists to prevent.
func portOwnerDepsForHost() (portOwnerDeps, bool) {
	return portOwnerDeps{}, false
}

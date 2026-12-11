package config

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// EnsureFresh runs on the request path while Reload runs from ScanLoop. The
// lastScan read used to be unlocked, which is a data race even though a stale
// timestamp would be harmless. This test must exercise both functions
// concurrently (run it with -race).
func TestRegistryConcurrentReloadAndEnsureFresh(t *testing.T) {
	configDir := t.TempDir()
	path := filepath.Join(UsersDir(configDir), "alice.yaml")
	if err := EnsureUserConfig(path); err != nil {
		t.Fatal(err)
	}

	r := NewUserRegistry(configDir)
	// Make EnsureFresh take the reload branch every time, so the two code
	// paths really overlap instead of only touching the cached read.
	r.scanEvery = time.Nanosecond
	r.Reload()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				r.Reload()
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				r.EnsureFresh()
				if r.GetUser("alice") == nil {
					t.Error("alice disappeared during a concurrent reload")
					return
				}
			}
		}()
	}
	wg.Wait()
}

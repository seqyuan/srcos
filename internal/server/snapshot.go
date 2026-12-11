package server

import (
	"fmt"
	"sync"
	"time"

	"github.com/seqyuan/srcos/internal/runtime"
)

// This file is the instance-record snapshot /-/metrics reads.
//
// /-/metrics is unauthenticated (a scrape cannot hold a session), while
// runtime.ListInstances is a directory read plus one YAML parse per record and
// a sort — around a second at ten thousand instances. Doing that per scrape
// turns a monitoring endpoint into a way to make the gateway do unbounded work,
// and it scales with data the caller never sees.
//
// The scan tick already lists the records every ten seconds for the lifecycle
// consumers. That tick now publishes its result here, and metrics reads the
// published copy: one scan per tick instead of one scan per scrape. A cold
// cache (startup, or a deployment running without the scan loop) triggers at
// most one bounded refresh — concurrent scrapes wait for that refresh instead of
// starting their own — and a failure is reported as a metric rather than as
// "zero instances".

const (
	// instanceSnapshotTTL is how old a published snapshot may be before a
	// metrics scrape refreshes it. The scan tick is 10s, so in a normal
	// deployment metrics never refreshes on its own.
	instanceSnapshotTTL = 30 * time.Second
	// instanceSnapshotRetry bounds how often a *failed* scan is retried. Without
	// it, a scrape storm against a broken data directory would run one full
	// scan per scrape.
	instanceSnapshotRetry = 5 * time.Second
	// instanceSnapshotWait bounds how long a caller waits for an in-flight
	// refresh before reporting that the snapshot is not ready.
	instanceSnapshotWait = 5 * time.Second
)

// instanceSnapshot is a lock-guarded copy of the instance records plus the state
// needed to coalesce refreshes.
type instanceSnapshot struct {
	// list performs one full listing. Injected so tests count scans instead of
	// filling a directory with 10k records.
	list func() ([]*runtime.Instance, error)

	mu      sync.Mutex
	insts   []*runtime.Instance
	updated time.Time
	lastErr error
	lastTry time.Time
	// running is the in-flight refresh, if any: waiters block on it instead of
	// starting a second listing.
	running chan struct{}
}

func newInstanceSnapshot(list func() ([]*runtime.Instance, error)) *instanceSnapshot {
	return &instanceSnapshot{list: list}
}

// refresh performs exactly one listing (or joins the one in flight) and
// publishes the result. The scan tick calls it directly: a tick wants a fresh
// view, but it must not run alongside a metrics-triggered refresh for the same
// data.
func (s *instanceSnapshot) refresh() ([]*runtime.Instance, time.Time, error) {
	s.mu.Lock()
	if s.running != nil {
		ch := s.running
		s.mu.Unlock()
		select {
		case <-ch:
		case <-time.After(instanceSnapshotWait):
			return nil, time.Time{}, fmt.Errorf("instance record scan is still in progress")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.insts, s.updated, s.lastErr
	}
	ch := make(chan struct{})
	s.running = ch
	s.mu.Unlock()

	insts, err := s.list()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastTry = time.Now()
	if err == nil {
		s.insts, s.updated, s.lastErr = insts, s.lastTry, nil
	} else {
		// Keep the last good snapshot: stale records are more useful than none,
		// and lastErr is published so the caller does not mistake them for
		// current.
		s.lastErr = err
	}
	s.running = nil
	close(ch)
	return s.insts, s.updated, s.lastErr
}

// get returns the snapshot, refreshing it only when it is cold or older than
// ttl. The third return is the outcome of the most recent scan: a non-nil error
// means the data (if any) is stale, not that the caller asked too early.
func (s *instanceSnapshot) get(ttl time.Duration) ([]*runtime.Instance, time.Time, error) {
	s.mu.Lock()
	fresh := s.insts != nil && time.Since(s.updated) < ttl
	if fresh {
		insts, updated, err := s.insts, s.updated, s.lastErr
		s.mu.Unlock()
		return insts, updated, err
	}
	// A cold cache whose last attempt just failed: report the failure instead of
	// scanning again. This is what keeps a scrape storm over a broken records
	// directory to one scan per retry window.
	if s.insts == nil && s.lastErr != nil && time.Since(s.lastTry) < instanceSnapshotRetry {
		err := s.lastErr
		s.mu.Unlock()
		return nil, time.Time{}, err
	}
	s.mu.Unlock()
	return s.refresh()
}

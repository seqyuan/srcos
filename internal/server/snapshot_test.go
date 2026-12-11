package server

import (
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/seqyuan/srcos/internal/runtime"
)

// countingLister stands in for runtime.ListInstances so a test can count full
// scans instead of measuring how long a big directory takes.
type countingLister struct {
	mu    sync.Mutex
	scans int
	insts []*runtime.Instance
	err   error
}

func (c *countingLister) list() ([]*runtime.Instance, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.scans++
	return c.insts, c.err
}

func (c *countingLister) set(insts []*runtime.Instance, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.insts, c.err = insts, err
}

func (c *countingLister) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.scans
}

func scrapeMetrics(t *testing.T, srv *Server) string {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/-/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("metrics = %d %s", rec.Code, rec.Body)
	}
	return rec.Body.String()
}

// /-/metrics is unauthenticated, so one full record scan per scrape would let
// anyone who can reach it make the gateway do work proportional to the instance
// count. Concurrent scrapes must share one refresh.
func TestMetricsScansOnceForConcurrentScrapes(t *testing.T) {
	srv := newHealthServer(t, "")
	lister := &countingLister{insts: []*runtime.Instance{
		{ID: "alice-demo-a", User: "alice", Tool: "demo", Kind: "task", State: runtime.StateRunning},
	}}
	srv.instances = newInstanceSnapshot(lister.list)

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := scrapeMetrics(t, srv)
			for _, want := range []string{`srcos_instances{state="running"} 1`, "srcos_instances_error 0"} {
				if !strings.Contains(body, want) {
					t.Errorf("metrics missing %q:\n%s", want, body)
				}
			}
		}()
	}
	wg.Wait()
	if got := lister.count(); got != 1 {
		t.Fatalf("%d full scans for 32 concurrent scrapes, want 1", got)
	}

	// Once the snapshot is warm, repeated scrapes stay free.
	for i := 0; i < 5; i++ {
		_ = scrapeMetrics(t, srv)
	}
	if got := lister.count(); got != 1 {
		t.Fatalf("%d full scans after the cache warmed up, want 1", got)
	}
}

// A failed scan must be visible as a metric, not as "zero instances", and a
// scrape storm over a broken directory must not run one scan per request.
func TestMetricsReportsAScanFailure(t *testing.T) {
	srv := newHealthServer(t, "")
	lister := &countingLister{err: errors.New("records unreadable")}
	srv.instances = newInstanceSnapshot(lister.list)

	body := scrapeMetrics(t, srv)
	if !strings.Contains(body, "srcos_instances_error 1") {
		t.Fatalf("a failed scan must be reported:\n%s", body)
	}
	if strings.Contains(body, "srcos_instances{state=") {
		t.Fatalf("a failed scan must not look like an empty deployment:\n%s", body)
	}
	_ = scrapeMetrics(t, srv)
	_ = scrapeMetrics(t, srv)
	if got := lister.count(); got != 1 {
		t.Fatalf("%d scans for 3 scrapes over a broken directory, want 1 (retry is bounded)", got)
	}
}

// The scan tick publishes the snapshot; metrics then reads it without scanning
// again.
func TestScanTickFeedsTheMetricsSnapshot(t *testing.T) {
	srv := newHealthServer(t, "")
	lister := &countingLister{insts: []*runtime.Instance{
		{ID: "alice-demo-a", User: "alice", Tool: "demo", Kind: "task", State: runtime.StateRunning},
	}}
	srv.instances = newInstanceSnapshot(lister.list)

	if body := scrapeMetrics(t, srv); !strings.Contains(body, `srcos_instances{state="running"} 1`) {
		t.Fatalf("metrics missing the initial snapshot:\n%s", body)
	}

	// A tick sees a second instance.
	lister.set([]*runtime.Instance{
		{ID: "alice-demo-a", User: "alice", Tool: "demo", Kind: "task", State: runtime.StateRunning},
		{ID: "alice-demo-b", User: "alice", Tool: "demo", Kind: "task", State: runtime.StateRunning},
	}, nil)
	if _, ok := srv.listInstances(); !ok {
		t.Fatal("the scan tick failed")
	}

	if body := scrapeMetrics(t, srv); !strings.Contains(body, `srcos_instances{state="running"} 2`) {
		t.Fatalf("metrics did not read the tick's snapshot:\n%s", body)
	}
	if got := lister.count(); got != 2 {
		t.Fatalf("%d scans, want 2 (one cold cache refresh plus one tick)", got)
	}
}

// Stale data is better than none, but the error must still be reported so the
// stale counts are not mistaken for current ones.
func TestStaleSnapshotKeepsTheLastGoodDataAndReportsTheError(t *testing.T) {
	lister := &countingLister{insts: []*runtime.Instance{
		{ID: "alice-demo-a", User: "alice", Tool: "demo", Kind: "task", State: runtime.StateRunning},
	}}
	snap := newInstanceSnapshot(lister.list)
	if _, _, err := snap.get(time.Minute); err != nil {
		t.Fatalf("first scan: %v", err)
	}

	lister.set(nil, errors.New("records unreadable"))
	insts, updated, err := snap.get(0) // everything is stale with a zero TTL
	if err == nil {
		t.Fatal("a failed rescan must surface its error even when stale data exists")
	}
	if len(insts) != 1 || insts[0].ID != "alice-demo-a" {
		t.Fatalf("the last good snapshot was dropped: %v", insts)
	}
	if updated.IsZero() {
		t.Fatal("the snapshot lost its timestamp")
	}
}

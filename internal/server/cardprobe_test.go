package server

import (
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/seqyuan/srcos/internal/config"
)

// A card's liveness is a probe, and a probe must be three things: bounded, off
// the request path for slow hosts, and never a scanner for addresses the proxy
// itself would refuse.

func TestCardProbeReportsAListenerUp(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	p := newCardProber()
	if got := p.State("127.0.0.1", port); got != "up" {
		t.Fatalf("state = %q, want up", got)
	}
	// Cached: a second call must not dial again.
	p.mu.Lock()
	before := p.entries[net.JoinHostPort("127.0.0.1", strconv.Itoa(port))].at
	p.mu.Unlock()
	if got := p.State("127.0.0.1", port); got != "up" {
		t.Fatalf("cached state = %q", got)
	}
	p.mu.Lock()
	after := p.entries[net.JoinHostPort("127.0.0.1", strconv.Itoa(port))].at
	p.mu.Unlock()
	if !after.Equal(before) {
		t.Error("the cache entry was refreshed on a hit")
	}
}

func TestCardProbeReportsAClosedPortDown(t *testing.T) {
	// Bind and close to get a port that refuses connections.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	p := newCardProber()
	if got := p.State("127.0.0.1", port); got != "down" {
		t.Fatalf("state = %q, want down", got)
	}
}

// A card pointing at a link-local (metadata) address must never be dialed: the
// probe returns "unknown", which is the honest answer for "we refuse to check".
func TestCardProbeRefusesNonPrivateHosts(t *testing.T) {
	p := newCardProber()
	dialed := false
	p.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialed = true
		return nil, context.DeadlineExceeded
	}
	for _, host := range []string{"169.254.169.254", "8.8.8.8"} {
		if got := p.State(host, 80); got != "unknown" {
			t.Errorf("%s: state = %q, want unknown", host, got)
		}
	}
	if dialed {
		t.Fatal("a metadata/public address was dialed")
	}
}

// A slow backend must not hold the page: the render gets "unknown" quickly and
// the probe finishes in the background.
func TestCardProbeDoesNotBlockOnASlowHost(t *testing.T) {
	p := newCardProber()
	release := make(chan struct{})
	p.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		<-release
		return nil, context.DeadlineExceeded
	}
	p.now = func() time.Time { return time.Now() }

	start := time.Now()
	got := p.State("127.0.0.1", 65000)
	elapsed := time.Since(start)
	close(release)

	if got != "unknown" {
		t.Fatalf("state = %q, want unknown while the probe is in flight", got)
	}
	if elapsed > 2*cardProbeWait+200*time.Millisecond {
		t.Fatalf("State blocked for %v; it must return within %v", elapsed, cardProbeWait)
	}
}

// Results expire, so a card that comes back is reported up again.
func TestCardProbeCacheExpires(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	p := newCardProber()
	clock := time.Now()
	p.now = func() time.Time { return clock }
	if got := p.State("127.0.0.1", port); got != "up" {
		t.Fatalf("state = %q", got)
	}
	clock = clock.Add(cardProbeTTL + time.Second)
	// Age the entry so the next State re-probes instead of trusting it.
	p.mu.Lock()
	key := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	e := p.entries[key]
	e.up = false
	p.entries[key] = e
	p.mu.Unlock()
	if got := p.State("127.0.0.1", port); got != "up" {
		t.Fatalf("state after expiry = %q, want a fresh probe (up)", got)
	}
}

// cardStates keys by "host:port", matching what the renderer looks up.
func TestCardStatesKeyingAndDefaultHost(t *testing.T) {
	p := newCardProber()
	p.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, context.DeadlineExceeded
	}
	states := p.cardStates([]config.ServiceConfig{
		{Host: "", Port: 8888},
		{Host: "127.0.0.1", Port: 9999},
	})
	if _, ok := states["127.0.0.1:8888"]; !ok {
		t.Errorf("an empty host must default to 127.0.0.1: %v", states)
	}
	for k := range states {
		if strings.Count(k, ":") != 1 {
			t.Errorf("unexpected key shape %q", k)
		}
	}
}

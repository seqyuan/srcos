package server

import (
	"context"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/seqyuan/srcos/internal/config"
)

// This file answers one question the home page asks per card: is the thing
// behind this manual forward reachable right now?
//
// It exists because the two kinds of "service" on the dashboard are different
// facts (plan §0.5): platform instances are reconciled every tick, but a config
// card is just host:port the user typed — it may point at a Jupyter on another
// machine, or at nothing at all. There is no reconciliation result to reuse, so
// the only honest answer is a probe, and a probe must be cautious:
//
//   - **Bounded**: 1s dial timeout, a small global concurrency cap, and results
//     cached for 20s. A dashboard refresh cannot become a fan-out of dials.
//   - **Off the request path**: the first render of a cold key returns
//     "unknown" (or waits at most cardProbeWait for a very fast local answer)
//     instead of blocking the page on a dead host.
//   - **Not a new capability**: the host is validated with the same
//     private/loopback rule the proxy uses (config.ResolveAllowedIPs), so a card
//     cannot turn the probe into an SSRF scanner for public or metadata
//     addresses.
//
// Notably it is NOT a "reuse the instance reconcile" shortcut: a card has no
// instance record, and pretending otherwise would be a fabricated status.

const (
	cardProbeTTL      = 20 * time.Second
	cardProbeTimeout  = 1 * time.Second
	cardProbeWait     = 150 * time.Millisecond
	cardProbeParallel = 16
)

// cardProber is the per-gateway probe cache.
type cardProber struct {
	mu       sync.Mutex
	entries  map[string]cardProbeEntry
	inflight map[string]chan struct{}
	sem      chan struct{}
	// now and dial are seams for tests.
	now  func() time.Time
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

type cardProbeEntry struct {
	// known is false when the probe refused to dial (an address the proxy
	// itself would not accept). That is "unknown", not "down": a host we
	// decline to check is not a host we have proven broken.
	known bool
	up    bool
	at    time.Time
}

func newCardProber() *cardProber {
	return &cardProber{
		entries:  map[string]cardProbeEntry{},
		inflight: map[string]chan struct{}{},
		sem:      make(chan struct{}, cardProbeParallel),
		now:      time.Now,
		dial:     (&net.Dialer{}).DialContext,
	}
}

// State reports "up", "down" or "unknown" for one card endpoint.
//
// The names are the three honest answers: a TCP listener answering is "up"; a
// refused/timed-out dial is "down"; and anything we have not (or cannot) check
// is "unknown" — never guessed as "down", because a host we refuse to probe is
// not a broken host.
func (p *cardProber) State(host string, port int) string {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	now := p.now()

	p.mu.Lock()
	if e, ok := p.entries[addr]; ok && now.Sub(e.at) < cardProbeTTL {
		p.mu.Unlock()
		return entryState(e)
	}
	wait, running := p.inflight[addr]
	if !running {
		wait = make(chan struct{})
		p.inflight[addr] = wait
		go p.probe(addr, host, port, wait)
	}
	p.mu.Unlock()

	// A local loopback dial answers in microseconds, so waiting briefly makes
	// the common case accurate on the first render. A slow or dead backend
	// leaves the card "unknown" until the background probe lands.
	select {
	case <-wait:
		p.mu.Lock()
		e, ok := p.entries[addr]
		p.mu.Unlock()
		if ok {
			return entryState(e)
		}
		return "unknown"
	case <-time.After(cardProbeWait):
		return "unknown"
	}
}

// entryState turns a cached entry into the three-valued answer.
func entryState(e cardProbeEntry) string {
	switch {
	case !e.known:
		return "unknown"
	case e.up:
		return "up"
	default:
		return "down"
	}
}

// probe performs one validated dial and caches the outcome.
func (p *cardProber) probe(addr, host string, port int, done chan struct{}) {
	defer close(done)
	entry := cardProbeEntry{at: p.now()}
	// Validation first: a link-local/metadata address must never be dialed,
	// even by a probe. A host the proxy would refuse is "unknown" — we have
	// not checked it and we cannot be the component that does.
	ctx, cancel := context.WithTimeout(context.Background(), cardProbeTimeout)
	defer cancel()
	if ips, err := config.ResolveAllowedIPs(ctx, host); err == nil && len(ips) > 0 {
		entry.known = true
		p.sem <- struct{}{}
		conn, derr := p.dial(ctx, "tcp", net.JoinHostPort(ips[0].String(), strconv.Itoa(port)))
		<-p.sem
		if derr == nil {
			entry.up = true
			_ = conn.Close()
		}
	}

	p.mu.Lock()
	p.entries[addr] = entry
	delete(p.inflight, addr)
	p.mu.Unlock()
}

// cardStates probes every card endpoint of one user's dashboard.
//
// It returns a map keyed by "host:port" (what the renderer has), and reuses the
// cache so a burst of users with the same backend dials once.
func (p *cardProber) cardStates(services []config.ServiceConfig) map[string]string {
	out := make(map[string]string, len(services))
	for _, s := range services {
		host := s.Host
		if host == "" {
			host = "127.0.0.1"
		}
		key := net.JoinHostPort(host, strconv.Itoa(s.Port))
		out[key] = p.State(host, s.Port)
	}
	return out
}

/*
 * Copyright (c) 2026. TxnLab Inc.
 * All Rights reserved.
 */

package nfd

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/coredns/coredns/plugin/pkg/log"
)

const (
	// defaultFetchTimeout bounds one NFD fetch. A found NFD costs three sequential algod
	// round trips (registry box, app global state, boxes with values) and a not-found
	// name two (registry box 404, V1 account 404) - milliseconds when algod is healthy.
	defaultFetchTimeout = 3 * time.Second
	// defaultMaxConcurrentFetches bounds the algod fetches in flight across all queries.
	defaultMaxConcurrentFetches = 64
	// defaultSlotWait is how long a fetch waits for a free slot before failing with
	// ErrFetchOverloaded. Long enough to absorb an ordinary burst (e.g. many cache
	// entries expiring together) while algod is healthy, short enough that waiters
	// stay bounded at roughly arrival-rate x slotWait during a flood.
	defaultSlotWait = 200 * time.Millisecond
	// overloadLogInterval rate-limits the summary logs for rejected fetches.
	overloadLogInterval = 10 * time.Second
	// defaultProbeFetches is the separate in-flight budget for names the known-names set
	// does not contain. A random-name flood can only fill this lane, never the main one.
	defaultProbeFetches = 4
)

// ErrFetchOverloaded is returned when no fetch slot frees up within the slot wait. It is
// not ErrNfdNotFound, so fetchNFDs never negatively caches it and the query is SERVFAIL.
// It is deliberately not logged per query: it fires at flood rates, so guardedFetcher
// logs a rate-limited count instead.
var ErrFetchOverloaded = errors.New("too many nfd fetches in flight")

// NewAlgodTransport returns the HTTP transport for the algod client. Without one the SDK
// uses http.DefaultTransport, which keeps only 2 idle connections per host: under load
// nearly every algod call would then dial a fresh TCP connection and leave the old one in
// TIME_WAIT. Each guarded fetch makes its algod calls sequentially, so it holds at most
// one connection at a time. The client's concurrent users are the main lane, the probe
// lane and the known-names registry listing; sizing both the idle pool and the hard
// per-host ceiling to their sum means no fetch ever waits for a connection while holding
// a slot, and every one reuses a warm connection.
func NewAlgodTransport() *http.Transport {
	const maxConns = defaultMaxConcurrentFetches + defaultProbeFetches + 1
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = maxConns
	tr.MaxIdleConnsPerHost = maxConns
	tr.MaxConnsPerHost = maxConns
	tr.IdleConnTimeout = 90 * time.Second
	return tr
}

// guardedFetcher wraps an NfdFetcher so that a flood of uncached names cannot pile up
// unbounded work against algod. Each name is fetched on its own, and:
//   - concurrent lookups of the same name share one fetch (singleflight),
//   - at most maxInFlight fetches run at once; a fetch waits up to slotWait for a slot
//     and then fails with ErrFetchOverloaded rather than queueing indefinitely
//     (unbounded queueing is what exhausted memory),
//   - every fetch runs under a timeout, detached from any single caller's context so
//     one caller giving up does not fail the others sharing the fetch.
//
// With a known-names set attached (withKnownNames), names the set does not contain
// take a separate, small probe lane with no slot wait. When that lane is full the name
// is presumed not to exist: the lookup reports ErrNfdNotFound (NXDOMAIN, negatively
// cached like any not-found) without touching algod. Outside a flood the probe lane is
// free, so unknown names are still fetched - which is how a name minted since the last
// set refresh resolves. Known names never compete with the flood.
type guardedFetcher struct {
	inner    NfdFetcher
	timeout  time.Duration
	slotWait time.Duration
	slots    chan struct{}
	group    singleflight.Group

	known      nameSet
	probeSlots chan struct{}

	overloaded rateLog
	presumed   rateLog

	// joined, when set (tests only), is called once a caller is attached to the
	// singleflight call for name, before it waits for the result.
	joined func(name string)
	// waiting, when set (tests only), is called when a fetch starts waiting for a slot.
	waiting func()
}

// rateLog counts events and logs the running count at most once per overloadLogInterval,
// so a flood produces a handful of lines rather than one per query.
type rateLog struct {
	count       atomic.Int64
	lastLogNano atomic.Int64
}

func (r *rateLog) note(format string, args ...any) {
	r.count.Add(1)
	now := time.Now().UnixNano()
	last := r.lastLogNano.Load()
	if now-last < int64(overloadLogInterval) || !r.lastLogNano.CompareAndSwap(last, now) {
		return
	}
	log.Warningf(format, append([]any{r.count.Swap(0)}, args...)...)
}

func newGuardedFetcher(inner NfdFetcher, timeout, slotWait time.Duration, maxInFlight int) *guardedFetcher {
	return &guardedFetcher{
		inner:    inner,
		timeout:  timeout,
		slotWait: slotWait,
		slots:    make(chan struct{}, maxInFlight),
	}
}

// withKnownNames routes names outside known through a probe lane of probeBudget slots.
func (g *guardedFetcher) withKnownNames(known nameSet, probeBudget int) *guardedFetcher {
	g.known = known
	g.probeSlots = make(chan struct{}, probeBudget)
	return g
}

// FetchNfdDnsVals keeps the inner fetcher's contract: an empty map for no names,
// ErrNfdNotFound only when every name was not found, any other error wins, otherwise
// the found names are returned.
func (g *guardedFetcher) FetchNfdDnsVals(ctx context.Context, names []string) (map[string]Properties, error) {
	retMap := map[string]Properties{}
	if len(names) == 0 {
		return retMap, nil
	}
	type result struct {
		name  string
		props Properties
		err   error
	}
	results := make([]result, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			props, err := g.fetchOne(ctx, name)
			results[i] = result{name: name, props: props, err: err}
		})
	}
	wg.Wait()

	notFound := 0
	for _, r := range results {
		switch {
		case r.err == nil:
			retMap[r.name] = r.props
		case errors.Is(r.err, ErrNfdNotFound):
			notFound++
		default:
			return nil, r.err
		}
	}
	if notFound == len(names) {
		return nil, ErrNfdNotFound
	}
	return retMap, nil
}

func (g *guardedFetcher) fetchOne(ctx context.Context, name string) (Properties, error) {
	ch := g.group.DoChan(name, func() (any, error) {
		viaProbe := g.known != nil && !g.known.Known(name)
		if viaProbe {
			select {
			case g.probeSlots <- struct{}{}:
				defer func() { <-g.probeSlots }()
			default:
				g.presumed.note("nfd probe lane full: answered %d names outside the known-names set as not found without fetching; limit %d in flight",
					cap(g.probeSlots))
				return nil, ErrNfdNotFound
			}
		} else {
			if !g.acquireSlot() {
				g.overloaded.note("nfd fetch budget exhausted: rejected %d fetches (SERVFAIL) since last report; limit %d in flight, %s slot wait",
					cap(g.slots), g.slotWait)
				return nil, ErrFetchOverloaded
			}
			defer func() { <-g.slots }()
		}

		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), g.timeout)
		defer cancel()
		vals, err := g.inner.FetchNfdDnsVals(fetchCtx, []string{name})
		if err != nil {
			return nil, err
		}
		props, found := vals[name]
		if !found {
			return nil, ErrNfdNotFound
		}
		if viaProbe {
			// a name minted since the last set reload: route it as known from now on.
			// Only probe-lane finds are added; known names are already in the set.
			g.known.Add(name)
		}
		return props, nil
	})
	if g.joined != nil {
		g.joined(name)
	}
	select {
	case res := <-ch:
		if res.Err != nil {
			return Properties{}, res.Err
		}
		return res.Val.(Properties), nil
	case <-ctx.Done():
		return Properties{}, ctx.Err()
	}
}

// acquireSlot takes a fetch slot, waiting up to slotWait. It deliberately ignores the
// caller's context: the singleflight call it runs in is shared by every caller of the
// name, and slotWait already bounds the wait.
func (g *guardedFetcher) acquireSlot() bool {
	select {
	case g.slots <- struct{}{}:
		return true
	default:
	}
	if g.slotWait <= 0 {
		return false
	}
	if g.waiting != nil {
		g.waiting()
	}
	timer := time.NewTimer(g.slotWait)
	defer timer.Stop()
	select {
	case g.slots <- struct{}{}:
		return true
	case <-timer.C:
		return false
	}
}

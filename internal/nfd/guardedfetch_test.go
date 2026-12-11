/*
 * Copyright (c) 2026. TxnLab Inc.
 * All Rights reserved.
 */

package nfd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/algorand/go-algorand-sdk/v2/client/v2/algod"
	clog "github.com/coredns/coredns/plugin/pkg/log"
	"github.com/hashicorp/golang-lru/v2/expirable"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func props(name string) Properties {
	return Properties{Internal: map[string]string{"name": name}}
}

func keys(m map[string]Properties) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// joinCounter installs the test hook on g and returns a func that blocks until n callers
// have attached to a singleflight call, so tests never guess with sleeps.
func joinCounter(t *testing.T, g *guardedFetcher) func(n int32) {
	var joined atomic.Int32
	g.joined = func(string) { joined.Add(1) }
	return func(n int32) {
		t.Helper()
		require.Eventually(t, func() bool { return joined.Load() >= n }, 2*time.Second, time.Millisecond)
	}
}

func TestGuardedFetcher_Contract(t *testing.T) {
	errBoom := errors.New("algod down")
	inner := &mockNfdFetcher{fetchFunc: func(_ context.Context, _ clog.P, names []string) (map[string]Properties, error) {
		if len(names) != 1 {
			return nil, errors.New("guarded fetcher must fetch one name at a time")
		}
		switch names[0] {
		case "found.algo", "seg.found.algo":
			return map[string]Properties{names[0]: props(names[0])}, nil
		case "broken.algo":
			return nil, errBoom
		case "empty.algo":
			return map[string]Properties{}, nil
		default:
			return nil, ErrNfdNotFound
		}
	}}

	tests := []struct {
		name    string
		names   []string
		want    []string
		wantErr error
	}{
		{name: "no names", names: nil, want: []string{}},
		{name: "all found", names: []string{"found.algo", "seg.found.algo"}, want: []string{"found.algo", "seg.found.algo"}},
		{name: "some found", names: []string{"found.algo", "missing.found.algo"}, want: []string{"found.algo"}},
		{name: "all not found", names: []string{"nope.algo", "seg.nope.algo"}, wantErr: ErrNfdNotFound},
		{name: "absent from result is not found", names: []string{"empty.algo"}, wantErr: ErrNfdNotFound},
		{name: "other error wins over found", names: []string{"found.algo", "broken.algo"}, wantErr: errBoom},
		{name: "other error wins over not found", names: []string{"nope.algo", "broken.algo"}, wantErr: errBoom},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGuardedFetcher(inner, time.Second, 0, 8)
			got, err := g.FetchNfdDnsVals(context.Background(), tt.names)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.ElementsMatch(t, tt.want, keys(got))
		})
	}
}

// Concurrent lookups of one name must share a single upstream fetch.
func TestGuardedFetcher_DedupesConcurrentSameName(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	inner := &mockNfdFetcher{fetchFunc: func(_ context.Context, _ clog.P, names []string) (map[string]Properties, error) {
		calls.Add(1)
		<-release
		return map[string]Properties{names[0]: props(names[0])}, nil
	}}
	g := newGuardedFetcher(inner, time.Second, 0, 8)
	waitJoined := joinCounter(t, g)

	const callers = 20
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for range callers {
		wg.Go(func() {
			_, err := g.FetchNfdDnsVals(context.Background(), []string{"same.algo"})
			errs <- err
		})
	}
	waitJoined(callers) // every caller is attached while the fetch is still blocked
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), calls.Load())
}

// blockingFetcher holds every fetch until release is closed, signalling each start.
func blockingFetcher(started chan<- string, release <-chan struct{}) *mockNfdFetcher {
	return &mockNfdFetcher{fetchFunc: func(_ context.Context, _ clog.P, names []string) (map[string]Properties, error) {
		started <- names[0]
		<-release
		return map[string]Properties{names[0]: props(names[0])}, nil
	}}
}

// With no slot wait, callers past the in-flight budget fail fast instead of queueing,
// and a slot frees once a fetch completes.
func TestGuardedFetcher_FailsFastWhenSaturated(t *testing.T) {
	const budget = 3
	started := make(chan string, budget+1)
	release := make(chan struct{})
	g := newGuardedFetcher(blockingFetcher(started, release), time.Second, 0, budget)

	var wg sync.WaitGroup
	for _, n := range []string{"a.algo", "b.algo", "c.algo"} {
		wg.Go(func() {
			_, err := g.FetchNfdDnsVals(context.Background(), []string{n})
			assert.NoError(t, err)
		})
	}
	for range budget {
		<-started
	}

	_, err := g.FetchNfdDnsVals(context.Background(), []string{"d.algo"})
	require.ErrorIs(t, err, ErrFetchOverloaded)
	assert.NotZero(t, g.overloaded.lastLogNano.Load(), "the first rejection is reported immediately")

	close(release)
	wg.Wait()
	got, err := g.FetchNfdDnsVals(context.Background(), []string{"d.algo"})
	require.NoError(t, err)
	assert.Contains(t, got, "d.algo")
}

// A fetch waits up to slotWait for a slot: it succeeds when one frees within the wait,
// and is rejected when none does.
func TestGuardedFetcher_SlotWait(t *testing.T) {
	t.Run("slot frees within the wait", func(t *testing.T) {
		started := make(chan string, 2)
		release := make(chan struct{})
		g := newGuardedFetcher(blockingFetcher(started, release), time.Second, 2*time.Second, 1)
		parked := make(chan struct{}, 1)
		g.waiting = func() { parked <- struct{}{} }

		holderDone := make(chan error, 1)
		go func() {
			_, err := g.FetchNfdDnsVals(context.Background(), []string{"holder.algo"})
			holderDone <- err
		}()
		require.Equal(t, "holder.algo", <-started)

		waiterDone := make(chan error, 1)
		go func() {
			_, err := g.FetchNfdDnsVals(context.Background(), []string{"waiter.algo"})
			waiterDone <- err
		}()
		<-parked // the waiter found no free slot and is now waiting (up to 2s)
		close(release)

		require.NoError(t, <-holderDone)
		require.Equal(t, "waiter.algo", <-started)
		require.NoError(t, <-waiterDone)
	})

	t.Run("no slot within the wait", func(t *testing.T) {
		started := make(chan string, 1)
		release := make(chan struct{})
		defer close(release)
		const wait = 50 * time.Millisecond
		g := newGuardedFetcher(blockingFetcher(started, release), time.Second, wait, 1)

		go func() { _, _ = g.FetchNfdDnsVals(context.Background(), []string{"holder.algo"}) }()
		<-started

		start := time.Now()
		_, err := g.FetchNfdDnsVals(context.Background(), []string{"waiter.algo"})
		elapsed := time.Since(start)
		require.ErrorIs(t, err, ErrFetchOverloaded)
		assert.GreaterOrEqual(t, elapsed, wait, "must wait for a slot before rejecting")
		assert.Less(t, elapsed, time.Second)
	})
}

func TestGuardedFetcher_TimesOutSlowFetch(t *testing.T) {
	inner := &mockNfdFetcher{fetchFunc: func(ctx context.Context, _ clog.P, _ []string) (map[string]Properties, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	g := newGuardedFetcher(inner, 20*time.Millisecond, 0, 8)

	start := time.Now()
	_, err := g.FetchNfdDnsVals(context.Background(), []string{"slow.algo"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), time.Second)
}

// A caller that gives up returns promptly, but the shared fetch keeps running for the
// callers still waiting on it.
func TestGuardedFetcher_CallerCancelDoesNotFailSharedFetch(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	inner := &mockNfdFetcher{fetchFunc: func(ctx context.Context, _ clog.P, names []string) (map[string]Properties, error) {
		calls.Add(1)
		select {
		case <-release:
			return map[string]Properties{names[0]: props(names[0])}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	g := newGuardedFetcher(inner, 5*time.Second, 0, 8)
	waitJoined := joinCounter(t, g)

	impatient, cancel := context.WithCancel(context.Background())
	impatientErr := make(chan error, 1)
	go func() {
		_, err := g.FetchNfdDnsVals(impatient, []string{"shared.algo"})
		impatientErr <- err
	}()
	patientErr := make(chan error, 1)
	go func() {
		_, err := g.FetchNfdDnsVals(context.Background(), []string{"shared.algo"})
		patientErr <- err
	}()
	waitJoined(2)

	cancel()
	require.ErrorIs(t, <-impatientErr, context.Canceled)
	close(release)
	require.NoError(t, <-patientErr)
	assert.Equal(t, int32(1), calls.Load(), "both callers must share one fetch")
}

// Overload must never be negatively cached: the name is retried, and found, once
// capacity returns.
func TestGetNfdRRs_OverloadIsNotNegativelyCached(t *testing.T) {
	inner := &mockNfdFetcher{fetchFunc: func(_ context.Context, _ clog.P, names []string) (map[string]Properties, error) {
		return map[string]Properties{names[0]: {
			Internal:    map[string]string{"name": names[0], "owner": "owner"},
			UserDefined: map[string]string{"dns": `[{"name":"@","type":"a","rrData":["1.2.3.4"]}]`},
		}}, nil
	}}
	g := newGuardedFetcher(inner, time.Second, 0, 1)
	handler := &nfdRRHandler{
		nfdFetcher: g,
		nfdCache:   expirable.NewLRU[string, Properties](10, nil, time.Minute),
		rrCache:    expirable.NewLRU[string, []JsonRr](10, nil, time.Minute),
	}

	g.slots <- struct{}{} // exhaust the budget
	_, err := handler.GetNfdRRs(context.Background(), clog.P{}, "busy.algo.")
	require.ErrorIs(t, err, ErrFetchOverloaded)

	<-g.slots
	rrs, err := handler.GetNfdRRs(context.Background(), clog.P{}, "busy.algo.")
	require.NoError(t, err)
	require.Len(t, rrs, 1)
}

// Concurrent bursts must reuse pooled connections rather than dial anew each time, which
// is what http.DefaultTransport (2 idle conns per host) does past the second request.
func TestNewAlgodTransport_ReusesConnectionsUnderConcurrency(t *testing.T) {
	var dials atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(5 * time.Millisecond) // hold the conn so the burst is truly concurrent
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			dials.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	client := &http.Client{Transport: NewAlgodTransport()}
	const burst, rounds = 32, 5
	for range rounds {
		var wg sync.WaitGroup
		for range burst {
			wg.Go(func() {
				resp, err := client.Get(srv.URL)
				if assert.NoError(t, err) {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			})
		}
		wg.Wait()
	}
	// Every round after the first should be served from the idle pool.
	assert.LessOrEqual(t, dials.Load(), int32(burst), "connections were not reused across bursts")
}

type boxPage struct {
	Boxes     []boxJSON `json:"boxes"`
	NextToken string    `json:"next-token,omitempty"`
	Round     uint64    `json:"round,omitempty"`
}

type boxJSON struct {
	Name  []byte `json:"name"`
	Value []byte `json:"value,omitempty"`
}

// Box names and values come from the boxes endpoint with include=values, following
// next-token with every later page pinned to the first page's round.
func TestGetApplicationBoxes_PaginatesWithValues(t *testing.T) {
	type seen struct{ include, next, round string }
	var (
		mu       sync.Mutex
		requests []seen
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/applications/42/boxes" {
			// values must come from the listing, not per-box reads
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		q := r.URL.Query()
		mu.Lock()
		requests = append(requests, seen{q.Get("include"), q.Get("next"), q.Get("round")})
		mu.Unlock()

		var page boxPage
		switch q.Get("next") {
		case "":
			page = boxPage{Round: 500, NextToken: "b64:dG9rMQ==", Boxes: []boxJSON{
				{Name: []byte("u.dns"), Value: []byte(`[{"name":"@"}]`)},
				{Name: []byte("u.bio"), Value: []byte("not requested")},
			}}
		case "b64:dG9rMQ==":
			page = boxPage{Round: 500, Boxes: []boxJSON{
				{Name: []byte("v.blueskydid"), Value: []byte("did:plc:abc")},
			}}
		default:
			http.Error(w, "unexpected next token", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(page)
	}))
	defer srv.Close()

	client, err := algod.MakeClient(srv.URL, "token")
	require.NoError(t, err)
	f := &nfdFetcher{Client: client}

	got, err := f.GetApplicationBoxes(context.Background(), 42, []string{"u.dns", "v.blueskydid"})
	require.NoError(t, err)
	assert.Equal(t, map[string][]byte{
		"u.dns":        []byte(`[{"name":"@"}]`),
		"v.blueskydid": []byte("did:plc:abc"),
	}, got)

	require.Len(t, requests, 2)
	assert.Equal(t, seen{include: "values"}, requests[0])
	assert.Equal(t, seen{include: "values", next: "b64:dG9rMQ==", round: "500"}, requests[1])
}

func TestGetApplicationBoxes_StopsRunawayPagination(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(boxPage{Round: 1, NextToken: "b64:YQ=="})
	}))
	defer srv.Close()

	client, err := algod.MakeClient(srv.URL, "token")
	require.NoError(t, err)
	_, err = (&nfdFetcher{Client: client}).GetApplicationBoxes(context.Background(), 1, nil)
	require.ErrorContains(t, err, "exceeded")
	assert.Equal(t, int32(maxBoxPages), calls.Load())
}

/*
 * Copyright (c) 2026. TxnLab Inc.
 * All Rights reserved.
 */

package nfd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/algorand/go-algorand-sdk/v2/client/v2/algod"
	"github.com/algorand/go-algorand-sdk/v2/client/v2/indexer"
	"github.com/algorand/go-algorand-sdk/v2/types"
	clog "github.com/coredns/coredns/plugin/pkg/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// testRegistryID has no embedded V1 snapshot, so unit tests control both sets.
	testRegistryID    = 1234567
	mainnetRegistryID = 760937186
	testnetRegistryID = 84366825
)

func v1Address(t *testing.T, name string) types.Address {
	t.Helper()
	return v1AddressFor(t, name, testRegistryID)
}

func v1AddressFor(t *testing.T, name string, registryID uint64) types.Address {
	t.Helper()
	lsig, err := GetNFDSigNameLSIG(name, registryID)
	require.NoError(t, err)
	addr, err := lsig.Address()
	require.NoError(t, err)
	return addr
}

// The embedded mainnet snapshot must contain real V1-only NFDs (verified on chain to
// have no registry box), and a snapshot registry needs no indexer.
func TestV1Snapshot_Mainnet(t *testing.T) {
	require.True(t, HasV1Snapshot(mainnetRegistryID))
	require.True(t, HasV1Snapshot(testnetRegistryID))
	assert.False(t, HasV1Snapshot(testRegistryID))

	set, ok := v1Snapshot(mainnetRegistryID)
	require.True(t, ok)
	assert.Greater(t, len(set), 30000)
	assert.True(t, slices.IsSorted(set))
	for _, n := range []string{"janestreet.algo", "ravencoin.algo", "moonbag.algo", "theprincess.algo", "botique.algo", "nftstudio.algo", "mailboxmoney.algo"} {
		addr := v1AddressFor(t, n, mainnetRegistryID)
		assert.True(t, set.has(keyPrefix(addr[:])), n)
	}
	assert.False(t, set.has(keyPrefix(GetRegistryBoxNameForNFD("random-flood-name.algo"))))

	// V1 is ready at construction; only the V2 listing is outstanding.
	k := NewKnownNames(nil, nil, mainnetRegistryID)
	k.Stop()
	assert.NotNil(t, k.v1.Load())
	assert.True(t, k.Known("random-flood-name.algo"), "fail open until V2 loads")
	v2 := newPrefixSet(nil)
	k.v2.Store(&v2)
	assert.True(t, k.Known("janestreet.algo"))
	assert.False(t, k.Known("random-flood-name.algo"))
}

// With a snapshot, the loader lists only V2 and never calls the indexer.
func TestKnownNames_SnapshotSkipsIndexer(t *testing.T) {
	chain := &fakeChain{}
	ac, ic := chain.servers(t)
	k := NewKnownNames(ac, ic, mainnetRegistryID)
	defer k.Stop()

	k.Known("x.algo")
	require.Eventually(t, func() bool { return !k.Known("random-flood-name.algo") }, 2*time.Second, time.Millisecond)
	assert.True(t, k.Known("janestreet.algo"))
	assert.Zero(t, chain.v1Calls.Load(), "indexer must not be called when a snapshot is embedded")
	assert.NotZero(t, chain.v2Calls.Load())
}

// loadedKnownNames returns a KnownNames whose sets are already loaded with v2Names
// (by registry box hash) and v1Names (by LSIG address).
// The loader is stopped before it can start, so the sets stay exactly as given.
func loadedKnownNames(t *testing.T, v2Names, v1Names []string) *KnownNames {
	t.Helper()
	k := staticKnownNames()
	var v2, v1 []uint64
	for _, n := range v2Names {
		v2 = append(v2, keyPrefix(GetRegistryBoxNameForNFD(n)))
	}
	for _, n := range v1Names {
		addr := v1Address(t, n)
		v1 = append(v1, keyPrefix(addr[:]))
	}
	v2Set, v1Set := newPrefixSet(v2), newPrefixSet(v1)
	k.v2.Store(&v2Set)
	k.v1.Store(&v1Set)
	return k
}

func TestKnownNames_Membership(t *testing.T) {
	k := loadedKnownNames(t, []string{"patrick.algo", "mail.patrick.algo"}, []string{"janestreet.algo"})

	assert.True(t, k.Known("patrick.algo"), "V2 name")
	assert.True(t, k.Known("mail.patrick.algo"), "segment (has a registry box)")
	assert.True(t, k.Known("janestreet.algo"), "V1-only name via its LSIG account")
	assert.False(t, k.Known("jinduguojixianshangyule.algo"))
	assert.False(t, k.Known("www.patrick.algo"), "a record name under a root is not itself an NFD")

	k.Add("justminted.algo")
	assert.True(t, k.Known("justminted.algo"), "names found by a fetch are known from then on")
}

// staticKnownNames returns a KnownNames whose loader can never start (it has no clients).
func staticKnownNames() *KnownNames {
	k := NewKnownNames(nil, nil, testRegistryID)
	k.Stop()
	return k
}

func TestKnownNames_FailsOpenUntilBothSetsLoad(t *testing.T) {
	k := staticKnownNames()
	assert.True(t, k.Known("anything.algo"), "nothing loaded")

	v2 := newPrefixSet([]uint64{keyPrefix(GetRegistryBoxNameForNFD("patrick.algo"))})
	k.v2.Store(&v2)
	assert.True(t, k.Known("janestreet.algo"), "V1 set not loaded: a V1 name must not be routed as unknown")
	assert.True(t, k.Known("random.algo"), "V1 set not loaded: still fail open")

	v1 := newPrefixSet(nil)
	k.v1.Store(&v1)
	assert.False(t, k.Known("janestreet.algo"))
	assert.False(t, k.Known("random.algo"))
}

// fakeChain serves the two listings the loader uses: algod's registry box listing and
// the indexer's account search. v1Failures makes the first N indexer calls fail.
type fakeChain struct {
	v2Names    []string
	v1Names    []string
	v1Failures int32

	v2Calls atomic.Int32
	v1Calls atomic.Int32
}

func (f *fakeChain) servers(t *testing.T) (*algod.Client, *indexer.Client) {
	t.Helper()
	algodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.v2Calls.Add(1)
		var boxes []boxJSON
		for _, n := range f.v2Names {
			boxes = append(boxes, boxJSON{Name: GetRegistryBoxNameForNFD(n)})
		}
		writeJSON(w, boxPage{Round: 1, Boxes: boxes})
	}))
	t.Cleanup(algodSrv.Close)
	idxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.v1Calls.Add(1) <= f.v1Failures {
			http.Error(w, "indexer down", http.StatusServiceUnavailable)
			return
		}
		type acct struct {
			Address string `json:"address"`
		}
		var accts []acct
		for _, n := range f.v1Names {
			accts = append(accts, acct{v1Address(t, n).String()})
		}
		writeJSON(w, map[string]any{"accounts": accts})
	}))
	t.Cleanup(idxSrv.Close)

	ac, err := algod.MakeClient(algodSrv.URL, "token")
	require.NoError(t, err)
	ic, err := indexer.MakeClient(idxSrv.URL, "")
	require.NoError(t, err)
	return ac, ic
}

// The loader starts on first use, retries V1 with backoff while V2 keeps reloading,
// and stops completely on Stop.
func TestKnownNames_LoaderLifecycle(t *testing.T) {
	chain := &fakeChain{v2Names: []string{"patrick.algo"}, v1Names: []string{"janestreet.algo"}, v1Failures: 2}
	ac, ic := chain.servers(t)
	k := NewKnownNames(ac, ic, testRegistryID)
	k.refresh = 10 * time.Millisecond
	k.v1RetryMin, k.v1RetryMax = 5*time.Millisecond, 10*time.Millisecond

	time.Sleep(30 * time.Millisecond)
	assert.Zero(t, chain.v2Calls.Load()+chain.v1Calls.Load(), "nothing loads before the first lookup")

	assert.True(t, k.Known("random.algo"), "fails open before loading")
	require.Eventually(t, func() bool { return !k.Known("random.algo") }, 2*time.Second, time.Millisecond,
		"both sets load, V1 after its retries")
	assert.True(t, k.Known("patrick.algo"))
	assert.True(t, k.Known("janestreet.algo"))
	assert.Equal(t, int32(3), chain.v1Calls.Load(), "V1: two failures, then loaded once and never again")
	require.Eventually(t, func() bool { return chain.v2Calls.Load() >= 3 }, 2*time.Second, time.Millisecond,
		"V2 keeps reloading")

	k.Stop()
	after := chain.v2Calls.Load()
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, after, chain.v2Calls.Load(), "no reloads after Stop")
	assert.Equal(t, int32(3), chain.v1Calls.Load())
	k.Stop() // idempotent
}

// A KnownNames stopped before its first lookup (a reload whose servers never started)
// never contacts the chain.
func TestKnownNames_StopBeforeFirstUseNeverLoads(t *testing.T) {
	chain := &fakeChain{v2Names: []string{"patrick.algo"}}
	ac, ic := chain.servers(t)
	k := NewKnownNames(ac, ic, testRegistryID)
	k.Stop()

	assert.True(t, k.Known("random.algo"), "fail open")
	time.Sleep(30 * time.Millisecond)
	assert.Zero(t, chain.v2Calls.Load()+chain.v1Calls.Load())
}

func TestKnownNames_ListV1StopsRunawayPagination(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writeJSON(w, map[string]any{
			"accounts":   []map[string]string{{"address": v1Address(t, "janestreet.algo").String()}},
			"next-token": "more",
		})
	}))
	defer srv.Close()
	ic, err := indexer.MakeClient(srv.URL, "")
	require.NoError(t, err)

	_, err = NewKnownNames(nil, ic, testRegistryID).listV1(context.Background())
	require.ErrorContains(t, err, "exceeded")
	assert.Equal(t, int32(maxV1Pages), calls.Load())
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestKnownNames_ListV2PaginatesAndKeepsOnlyNameBoxes(t *testing.T) {
	nameBox := GetRegistryBoxNameForNFD("patrick.algo")
	segBox := GetRegistryBoxNameForNFD("mail.patrick.algo")
	addrBox := make([]byte, 41) // reverse-address style box: not a name
	copy(addrBox, nameBox[:8])  // even sharing a name's prefix, it must be ignored

	type seen struct{ limit, next, round, include string }
	var (
		mu       sync.Mutex
		requests []seen
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mu.Lock()
		requests = append(requests, seen{q.Get("limit"), q.Get("next"), q.Get("round"), q.Get("include")})
		mu.Unlock()
		switch q.Get("next") {
		case "":
			writeJSON(w, boxPage{Round: 77, NextToken: "b64:cGFnZTI=", Boxes: []boxJSON{{Name: nameBox}, {Name: addrBox}}})
		case "b64:cGFnZTI=":
			writeJSON(w, boxPage{Round: 77, Boxes: []boxJSON{{Name: segBox}, {Name: []byte("short")}}})
		default:
			http.Error(w, "bad token", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	client, err := algod.MakeClient(srv.URL, "token")
	require.NoError(t, err)
	k := NewKnownNames(client, nil, testRegistryID)

	set, err := k.listV2(context.Background())
	require.NoError(t, err)
	assert.Equal(t, newPrefixSet([]uint64{keyPrefix(nameBox), keyPrefix(segBox)}), set)

	require.Len(t, requests, 2)
	assert.Equal(t, seen{limit: "10000"}, requests[0], "names only: no include=values")
	assert.Equal(t, seen{limit: "10000", next: "b64:cGFnZTI=", round: "77"}, requests[1])
}

func TestKnownNames_ListV1Paginates(t *testing.T) {
	a1, a2 := v1Address(t, "janestreet.algo"), v1Address(t, "ravencoin.algo")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if q.Get("application-id") != strconv.Itoa(testRegistryID) || q.Get("exclude") != "all" {
			http.Error(w, "unexpected query "+r.URL.RawQuery, http.StatusBadRequest)
			return
		}
		type acct struct {
			Address string `json:"address"`
		}
		type page struct {
			Accounts  []acct `json:"accounts"`
			NextToken string `json:"next-token,omitempty"`
		}
		switch q.Get("next") {
		case "":
			writeJSON(w, page{Accounts: []acct{{a1.String()}}, NextToken: "tok"})
		case "tok":
			// the indexer hands back a token on the last page too; an empty page ends it
			writeJSON(w, page{Accounts: []acct{{a2.String()}}, NextToken: "tok2"})
		case "tok2":
			writeJSON(w, page{Accounts: []acct{}, NextToken: "tok3"})
		default:
			http.Error(w, "bad token", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	idx, err := indexer.MakeClient(srv.URL, "")
	require.NoError(t, err)
	k := NewKnownNames(nil, idx, testRegistryID)

	set, err := k.listV1(context.Background())
	require.NoError(t, err)
	assert.Equal(t, newPrefixSet([]uint64{keyPrefix(a1[:]), keyPrefix(a2[:])}), set)
	assert.Equal(t, int32(3), calls.Load())
}

// A failed V2 reload keeps the previous set rather than dropping protection.
func TestKnownNames_FailedReloadKeepsPreviousSet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	client, err := algod.MakeClient(srv.URL, "token")
	require.NoError(t, err)

	k := loadedKnownNames(t, []string{"patrick.algo"}, nil)
	k.algod = client
	k.reloadV2(context.Background())
	assert.True(t, k.Known("patrick.algo"))
	assert.False(t, k.Known("random.algo"))
}

// --- routing through guardedFetcher ---

type countingFetcher struct {
	calls   atomic.Int32
	release chan struct{}   // nil: return immediately
	started chan string     // optional
	hold    map[string]bool // names held until release; nil holds every name
}

func (c *countingFetcher) FetchNfdDnsVals(_ context.Context, names []string) (map[string]Properties, error) {
	c.calls.Add(1)
	if c.started != nil {
		c.started <- names[0]
	}
	if c.release != nil && (c.hold == nil || c.hold[names[0]]) {
		<-c.release
	}
	if names[0] == "absent.algo" {
		return nil, ErrNfdNotFound
	}
	return map[string]Properties{names[0]: props(names[0])}, nil
}

// recordingSet wraps a nameSet and records Add calls.
type recordingSet struct {
	nameSet
	mu    sync.Mutex
	added []string
}

func (r *recordingSet) Add(name string) {
	r.mu.Lock()
	r.added = append(r.added, name)
	r.mu.Unlock()
	r.nameSet.Add(name)
}

// Only probe-lane finds are learned: a known name found through the main lane is not
// re-added (that would mirror the whole V2 set into the extra map, under a write lock).
func TestGuardedFetcher_OnlyProbeLaneFindsAreAdded(t *testing.T) {
	set := &recordingSet{nameSet: loadedKnownNames(t, []string{"known.algo"}, nil)}
	g := newGuardedFetcher(&countingFetcher{}, time.Second, 0, 8).withKnownNames(set, 1)

	_, err := g.FetchNfdDnsVals(context.Background(), []string{"known.algo"})
	require.NoError(t, err)
	_, err = g.FetchNfdDnsVals(context.Background(), []string{"newmint.algo"})
	require.NoError(t, err)
	assert.Equal(t, []string{"newmint.algo"}, set.added)
}

func TestGuardedFetcher_UnknownNameUsesProbeLaneAndIsLearned(t *testing.T) {
	k := loadedKnownNames(t, []string{"known.algo"}, nil)
	inner := &countingFetcher{}
	g := newGuardedFetcher(inner, time.Second, 0, 8).withKnownNames(k, 1)

	got, err := g.FetchNfdDnsVals(context.Background(), []string{"newmint.algo"})
	require.NoError(t, err, "probe lane free: an unknown name is still fetched")
	assert.Contains(t, got, "newmint.algo")
	assert.True(t, k.Known("newmint.algo"), "a found name is added to the set")

	_, err = g.FetchNfdDnsVals(context.Background(), []string{"absent.algo"})
	require.ErrorIs(t, err, ErrNfdNotFound)
	assert.False(t, k.Known("absent.algo"), "a not-found name is not added")
}

func TestGuardedFetcher_FullProbeLanePresumesNotFoundWithoutFetching(t *testing.T) {
	k := loadedKnownNames(t, []string{"known.algo"}, nil)
	inner := &countingFetcher{release: make(chan struct{}), started: make(chan string, 4), hold: map[string]bool{"flood1.algo": true}}
	g := newGuardedFetcher(inner, time.Second, 0, 8).withKnownNames(k, 1)

	holder := make(chan error, 1)
	go func() {
		_, err := g.FetchNfdDnsVals(context.Background(), []string{"flood1.algo"})
		holder <- err
	}()
	require.Equal(t, "flood1.algo", <-inner.started)

	_, err := g.FetchNfdDnsVals(context.Background(), []string{"flood2.algo"})
	require.ErrorIs(t, err, ErrNfdNotFound, "probe lane full: presumed not found")
	assert.NotErrorIs(t, err, ErrFetchOverloaded)
	assert.Equal(t, int32(1), inner.calls.Load(), "the presumed name never reached algod")
	assert.NotZero(t, g.presumed.lastLogNano.Load(), "reported via the rate-limited log")

	// A known name is unaffected by the full probe lane.
	got, err := g.FetchNfdDnsVals(context.Background(), []string{"known.algo"})
	require.NoError(t, err)
	assert.Contains(t, got, "known.algo")
	assert.Equal(t, "known.algo", <-inner.started)

	close(inner.release)
	require.NoError(t, <-holder)
}

// A full main lane must not spill known names into the probe lane (or vice versa).
func TestGuardedFetcher_KnownNamesNeverUseProbeLane(t *testing.T) {
	k := loadedKnownNames(t, []string{"a.algo", "b.algo"}, nil)
	inner := &countingFetcher{release: make(chan struct{}), started: make(chan string, 4)}
	g := newGuardedFetcher(inner, time.Second, 0, 1).withKnownNames(k, 1)

	holder := make(chan error, 1)
	go func() {
		_, err := g.FetchNfdDnsVals(context.Background(), []string{"a.algo"})
		holder <- err
	}()
	<-inner.started

	_, err := g.FetchNfdDnsVals(context.Background(), []string{"b.algo"})
	require.ErrorIs(t, err, ErrFetchOverloaded, "known name with the main lane full is SERVFAIL, not presumed absent")

	close(inner.release)
	require.NoError(t, <-holder)
}

// The segment lookup for a plain record name (www.patrick.algo) presumed absent must
// still let the root's records answer: presumption yields not-found, not an error.
func TestGetNfdRRs_PresumedAbsentSegmentStillServesRoot(t *testing.T) {
	k := loadedKnownNames(t, []string{"patrick.algo"}, nil)
	inner := &mockNfdFetcher{fetchFunc: func(_ context.Context, _ clog.P, names []string) (map[string]Properties, error) {
		if names[0] != "patrick.algo" {
			t.Errorf("only the root should be fetched, got %s", names[0])
			return nil, ErrNfdNotFound
		}
		return map[string]Properties{"patrick.algo": {
			Internal:    map[string]string{"name": "patrick.algo", "owner": "owner"},
			UserDefined: map[string]string{"dns": `[{"name":"www.@","type":"a","rrData":["1.2.3.4"]}]`},
		}}, nil
	}}
	g := newGuardedFetcher(inner, time.Second, 0, 8).withKnownNames(k, 1)
	g.probeSlots <- struct{}{} // probe lane saturated by a flood
	handler := newCachingTestHandler(nil)
	handler.nfdFetcher = g

	rrs, err := handler.GetNfdRRs(context.Background(), clog.P{}, "www.patrick.algo.")
	require.NoError(t, err)
	require.Len(t, rrs, 1)
	assert.Equal(t, "www.patrick.algo.", rrs[0].Name)
}

// TestKnownNames_LiveMainnet loads the real sets. Opt-in: NFD_LIVE=1 go test -run Live ./internal/nfd
func TestKnownNames_LiveMainnet(t *testing.T) {
	if os.Getenv("NFD_LIVE") == "" {
		t.Skip("set NFD_LIVE=1 to run against mainnet nodely endpoints")
	}
	ac, err := algod.MakeClient("https://mainnet-api.4160.nodely.dev", "")
	require.NoError(t, err)
	ic, err := indexer.MakeClient("https://mainnet-idx.4160.nodely.dev", "")
	require.NoError(t, err)
	k := NewKnownNames(ac, ic, mainnetRegistryID)
	k.Stop() // the lists are loaded explicitly below; no background loader

	ctx := context.Background()
	start := time.Now()
	v2, err := k.listV2(ctx)
	require.NoError(t, err)
	t.Logf("V2 name boxes: %d (%s)", len(v2), time.Since(start))
	start = time.Now()
	v1, err := k.listV1(ctx)
	require.NoError(t, err)
	t.Logf("V1 accounts: %d (%s)", len(v1), time.Since(start))

	// The embedded snapshot must still cover every V1 account on chain (V1 can't grow;
	// a miss means the snapshot is stale and must be regenerated with go generate).
	snap, ok := v1Snapshot(mainnetRegistryID)
	require.True(t, ok)
	var missing int
	for _, key := range v1 {
		if !snap.has(key) {
			missing++
		}
	}
	assert.Zero(t, missing, "live V1 accounts missing from the embedded snapshot")

	k.v2.Store(&v2)
	k.v1.Store(&snap)

	for _, n := range []string{
		"patrick.algo", "agoogle.algo", "chaingang.algo", // V2
		"janestreet.algo", "ravencoin.algo", "moonbag.algo", "theprincess.algo", // V1-only (no registry box)
		"x402.nodely.algo", "bot.haystack.algo", // segments
	} {
		assert.True(t, k.Known(n), n)
	}
	for _, n := range []string{"jinduguojixianshangyule.algo", "zhizunbaijiale20130315.algo", "myrokulinkisbestcheaterq.algo"} {
		assert.False(t, k.Known(n), n)
	}
}

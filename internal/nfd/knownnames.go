/*
 * Copyright (c) 2026. TxnLab Inc.
 * All Rights reserved.
 */

package nfd

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/algorand/go-algorand-sdk/v2/client/v2/algod"
	"github.com/algorand/go-algorand-sdk/v2/client/v2/indexer"
	"github.com/algorand/go-algorand-sdk/v2/types"

	"github.com/coredns/coredns/plugin/pkg/log"
)

const (
	// defaultKnownRefresh is how often the V2 registry-box listing is reloaded. A name
	// minted since the last load is still found (fetched through the probe lane, then
	// added), so this only bounds staleness while a flood is saturating that lane.
	defaultKnownRefresh = 5 * time.Minute
	// knownLoadTimeout bounds one full listing (V2 is ~10 algod pages, V1 ~35 indexer pages).
	knownLoadTimeout = 2 * time.Minute
	// v1 retry backoff while the one-time V1 load keeps failing.
	defaultV1RetryMin = 15 * time.Second
	defaultV1RetryMax = 5 * time.Minute
	// registry box names for NFDs are sha256("name/"+name).
	registryNameBoxLen = 32
	// registryBoxPageLimit is the page size requested for the registry box listing.
	registryBoxPageLimit = 10000
	// maxRegistryBoxPages bounds the registry box listing. Mainnet has ~90k boxes (~10
	// pages at the requested size); the server may return fewer per page under its byte
	// limit, so this leaves two orders of magnitude of headroom.
	maxRegistryBoxPages = 1000
	// maxV1Pages bounds the indexer pagination (~35 pages of 1000 on mainnet today).
	maxV1Pages = 1000
)

// nameSet reports whether an NFD name is believed to exist, and learns names found by
// a fetch. guardedFetcher uses it only to route lookups, never to answer them directly.
type nameSet interface {
	Known(name string) bool
	Add(name string)
}

// prefixSet is a sorted set of 8-byte key prefixes. At ~100k entries a false match is
// ~100k/2^64, so it is exact for practical purposes, at 8 bytes per entry.
type prefixSet []uint64

func newPrefixSet(keys []uint64) prefixSet {
	slices.Sort(keys)
	return slices.Compact(keys)
}

func (p prefixSet) has(k uint64) bool {
	_, found := slices.BinarySearch(p, k)
	return found
}

func keyPrefix(b []byte) uint64 { return binary.BigEndian.Uint64(b[:8]) }

// KnownNames is the set of every existing NFD name, built from chain state:
//   - V2 names (and all segments) have a registry box named sha256("name/"+name),
//     listed from algod and reloaded every refresh interval;
//   - V1-only names have no box. They exist as LSIG accounts opted into the registry,
//     listed once from the indexer: V1 minting is permanently closed, so that set can
//     only shrink and never needs reloading.
//
// Until both sets have loaded, every name is reported known (fail open), so a pod that
// cannot reach the indexer behaves exactly as it would without this set.
//
// The loader starts on the first Known call, i.e. once the server is actually answering
// queries, and stops on Stop. Starting lazily rather than from a CoreDNS OnStartup hook
// matters on reload: caddy runs OnStartup before binding the new servers, and if binding
// fails the new instance is dropped without its OnShutdown, which would leak a loader.
// An instance that never serves a query never starts one.
type KnownNames struct {
	algod      *algod.Client
	indexer    *indexer.Client
	registryID uint64
	refresh    time.Duration
	v1RetryMin time.Duration
	v1RetryMax time.Duration

	v2 atomic.Pointer[prefixSet]
	v1 atomic.Pointer[prefixSet]

	mu    sync.RWMutex
	extra map[uint64]struct{} // names found through the probe lane, keyed like v2

	ctx       context.Context
	cancel    context.CancelFunc
	startOnce sync.Once
	done      chan struct{} // closed when the loader has fully stopped
}

func NewKnownNames(algodClient *algod.Client, indexerClient *indexer.Client, registryID uint64) *KnownNames {
	ctx, cancel := context.WithCancel(context.Background())
	return &KnownNames{
		algod:      algodClient,
		indexer:    indexerClient,
		registryID: registryID,
		refresh:    defaultKnownRefresh,
		v1RetryMin: defaultV1RetryMin,
		v1RetryMax: defaultV1RetryMax,
		extra:      map[uint64]struct{}{},
		ctx:        ctx,
		cancel:     cancel,
		done:       make(chan struct{}),
	}
}

func (k *KnownNames) v2Key(name string) uint64 {
	return keyPrefix(GetRegistryBoxNameForNFD(name))
}

func (k *KnownNames) v1Key(name string) (uint64, bool) {
	lsig, err := GetNFDSigNameLSIG(name, k.registryID)
	if err != nil {
		return 0, false
	}
	addr, err := lsig.Address()
	if err != nil {
		return 0, false
	}
	return keyPrefix(addr[:]), true
}

func (k *KnownNames) Known(name string) bool {
	k.start()
	v2, v1 := k.v2.Load(), k.v1.Load()
	if v2 == nil || v1 == nil {
		return true
	}
	key := k.v2Key(name)
	if v2.has(key) {
		return true
	}
	k.mu.RLock()
	_, added := k.extra[key]
	k.mu.RUnlock()
	if added {
		return true
	}
	v1key, ok := k.v1Key(name)
	return ok && v1.has(v1key)
}

// Add records a name the probe lane just found, so a name minted after the last box
// listing is routed as known from then on. Bounded by the number of new mints.
func (k *KnownNames) Add(name string) {
	key := k.v2Key(name)
	k.mu.Lock()
	k.extra[key] = struct{}{}
	k.mu.Unlock()
}

// start launches the loader once. It never starts after Stop.
func (k *KnownNames) start() {
	k.startOnce.Do(func() {
		if k.ctx.Err() != nil {
			close(k.done)
			return
		}
		go func() {
			defer close(k.done)
			k.run(k.ctx)
		}()
	})
}

// Stop cancels the loader (if started) and waits for it to exit. Safe to call more
// than once, and before or without a start.
func (k *KnownNames) Stop() {
	k.cancel()
	k.startOnce.Do(func() { close(k.done) })
	<-k.done
}

// run loads both sets and keeps the V2 set fresh until ctx is cancelled.
func (k *KnownNames) run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { k.loadV1UntilSuccess(ctx) })

	ticker := time.NewTicker(k.refresh)
	defer ticker.Stop()
	for {
		k.reloadV2(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (k *KnownNames) reloadV2(ctx context.Context) {
	loadCtx, cancel := context.WithTimeout(ctx, knownLoadTimeout)
	defer cancel()
	start := time.Now()
	set, err := k.listV2(loadCtx)
	if err != nil {
		if ctx.Err() == nil {
			log.Warningf("known names: registry box listing failed, keeping previous set: %v", err)
		}
		return
	}
	k.v2.Store(&set)
	log.Infof("known names: loaded %d registry name boxes in %s", len(set), time.Since(start).Round(time.Millisecond))
}

func (k *KnownNames) loadV1UntilSuccess(ctx context.Context) {
	backoff := k.v1RetryMin
	for {
		loadCtx, cancel := context.WithTimeout(ctx, knownLoadTimeout)
		start := time.Now()
		set, err := k.listV1(loadCtx)
		cancel()
		if err == nil {
			k.v1.Store(&set)
			log.Infof("known names: loaded %d V1 name accounts in %s", len(set), time.Since(start).Round(time.Millisecond))
			return
		}
		if ctx.Err() != nil {
			return
		}
		log.Warningf("known names: V1 account listing failed, retrying in %s (all names treated as known until loaded): %v", backoff, err)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(2*backoff, k.v1RetryMax)
	}
}

// listV2 pages through the registry's box names (no values), pinned to the first page's
// round, keeping only 32-byte name-hash boxes.
func (k *KnownNames) listV2(ctx context.Context) (prefixSet, error) {
	var (
		keys  = make([]uint64, 0, 64*1024)
		next  string
		round uint64
	)
	for page := 0; ; page++ {
		if page == maxRegistryBoxPages {
			return nil, fmt.Errorf("registry box listing exceeded %d pages", maxRegistryBoxPages)
		}
		req := k.algod.GetApplicationBoxes(k.registryID).Limit(registryBoxPageLimit)
		if next != "" {
			req = req.Next(next).Round(round)
		}
		resp, err := req.Do(ctx)
		if err != nil {
			return nil, err
		}
		if page == 0 {
			round = resp.Round
		}
		for _, box := range resp.Boxes {
			if len(box.Name) == registryNameBoxLen {
				keys = append(keys, keyPrefix(box.Name))
			}
		}
		if resp.NextToken == "" {
			return newPrefixSet(keys), nil
		}
		next = resp.NextToken
	}
}

// listV1 pages through the accounts opted into the registry. A V1 name's LSIG account
// is among them (the V1 fallback in FindNFDAppIDByName reads exactly that local state);
// the set also holds other registry LSIGs, which only costs a few extra entries.
func (k *KnownNames) listV1(ctx context.Context) (prefixSet, error) {
	var (
		keys = make([]uint64, 0, 64*1024)
		next string
	)
	for page := 0; ; page++ {
		if page == maxV1Pages {
			return nil, fmt.Errorf("registry account listing exceeded %d pages", maxV1Pages)
		}
		req := k.indexer.SearchAccounts().ApplicationId(k.registryID).Limit(1000).Exclude([]string{"all"})
		if next != "" {
			req = req.NextToken(next)
		}
		resp, err := req.Do(ctx)
		if err != nil {
			return nil, err
		}
		for _, acct := range resp.Accounts {
			addr, err := types.DecodeAddress(acct.Address)
			if err != nil {
				return nil, fmt.Errorf("decoding account %q: %w", acct.Address, err)
			}
			keys = append(keys, keyPrefix(addr[:]))
		}
		if resp.NextToken == "" || len(resp.Accounts) == 0 {
			return newPrefixSet(keys), nil
		}
		next = resp.NextToken
	}
}

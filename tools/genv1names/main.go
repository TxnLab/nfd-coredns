/*
 * Copyright (c) 2026. TxnLab Inc.
 * All Rights reserved.
 */

// Command genv1names writes the V1 known-names snapshot for one NFD registry: the
// 8-byte address prefixes of every LSIG account opted into the registry app, sorted
// and de-duplicated, as big-endian uint64s.
//
// V1 minting is permanently closed, so this list is complete once generated: a V1 NFD
// that later upgrades gains a registry name box (picked up by the live V2 listing), and
// one that disappears only leaves a harmless extra entry. Regenerate only to drop such
// entries. Run from internal/nfd via `go generate`.
package main

import (
	"context"
	"encoding/binary"
	"flag"
	"fmt"
	"log"
	"os"
	"slices"
	"time"

	"github.com/algorand/go-algorand-sdk/v2/client/v2/indexer"
	"github.com/algorand/go-algorand-sdk/v2/types"
)

func main() {
	indexerURL := flag.String("indexer", "", "indexer URL")
	registryID := flag.Uint64("registry", 0, "NFD registry app ID")
	out := flag.String("out", "", "output file")
	flag.Parse()
	if *indexerURL == "" || *registryID == 0 || *out == "" {
		flag.Usage()
		os.Exit(2)
	}

	client, err := indexer.MakeClient(*indexerURL, "")
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	var (
		keys []uint64
		next string
		lsig int
	)
	for page := 0; ; page++ {
		if page == 10000 {
			log.Fatal("too many pages")
		}
		req := client.SearchAccounts().ApplicationId(*registryID).Limit(1000).Exclude([]string{"all"})
		if next != "" {
			req = req.NextToken(next)
		}
		resp, err := req.Do(ctx)
		if err != nil {
			log.Fatalf("page %d: %v", page, err)
		}
		for _, acct := range resp.Accounts {
			addr, err := types.DecodeAddress(acct.Address)
			if err != nil {
				log.Fatalf("decoding %q: %v", acct.Address, err)
			}
			if acct.SigType == "lsig" {
				lsig++
			}
			keys = append(keys, binary.BigEndian.Uint64(addr[:8]))
		}
		if resp.NextToken == "" || len(resp.Accounts) == 0 {
			break
		}
		next = resp.NextToken
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)

	buf := make([]byte, 8*len(keys))
	for i, k := range keys {
		binary.BigEndian.PutUint64(buf[8*i:], k)
	}
	if err := os.WriteFile(*out, buf, 0o644); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("registry %d: wrote %d prefixes (%d lsig accounts) to %s\n", *registryID, len(keys), lsig, *out)
}

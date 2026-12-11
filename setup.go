/*
 * Copyright (c) 2024-2026. TxnLab Inc.
 * All Rights reserved.
 */

package main

import (
	"embed"
	"io/fs"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/algorand/go-algorand-sdk/v2/client/v2/algod"
	"github.com/algorand/go-algorand-sdk/v2/client/v2/indexer"
	"github.com/coredns/caddy"
	"github.com/miekg/dns"

	"github.com/coredns/coredns/plugin/file"

	"github.com/coredns/coredns/core/dnsserver"
	"github.com/coredns/coredns/plugin"
	"github.com/coredns/coredns/plugin/forward"
	"github.com/coredns/coredns/plugin/pkg/proxy"
	"github.com/coredns/coredns/plugin/pkg/transport"
	"github.com/coredns/coredns/plugin/pkg/upstream"

	"github.com/TxnLab/nfd-coredns/internal/nfd"
)

const (
	// defaults
	defRegId        = 760937186
	defAlgoXyzIp    = "34.8.101.7"
	defCacheMinutes = 1
)

func init() {
	plugin.Register(pluginName, setupNfd)
}

// Now embed in the binary the root zone definitions for algo.xyz and dotalgo.io (testing)
// since the NS records will point to our service yet there are certain 'root' entries
// we'll need to serve (like A record for algo.xyz for eg)
//
//go:embed internal/zones
var embeddedZones embed.FS

func setupNfd(c *caddy.Controller) error {
	pluginCfg, err := nfdParse(c)
	if err != nil {
		return plugin.Error(pluginName, err)
	}
	algoClient, err := algod.MakeClientWithTransport(pluginCfg.nodeUrl, pluginCfg.token, nil, nfd.NewAlgodTransport())
	if err != nil {
		return plugin.Error(pluginName, err)
	}
	// Optional known-names set: routes lookups for names that don't exist on chain away
	// from the main fetch budget. Its loader starts on the first query (not OnStartup:
	// a reload whose servers fail to bind never runs OnShutdown) and stops on shutdown.
	// Enabled when the V1 names are available: from the embedded snapshot for this
	// registry (mainnet and testnet ship one; the indexer is then unused), else from
	// the `indexer` directive.
	var knownNames *nfd.KnownNames
	if nfd.HasV1Snapshot(pluginCfg.registryID) || pluginCfg.indexerUrl != "" {
		var indexerClient *indexer.Client
		if pluginCfg.indexerUrl != "" && !nfd.HasV1Snapshot(pluginCfg.registryID) {
			indexerClient, err = indexer.MakeClient(pluginCfg.indexerUrl, "")
			if err != nil {
				return plugin.Error(pluginName, err)
			}
		}
		knownNames = nfd.NewKnownNames(algoClient, indexerClient, pluginCfg.registryID)
		c.OnShutdown(func() error {
			knownNames.Stop()
			return nil
		})
	}
	serverZone := dnsserver.GetConfig(c).Zone
	dnsserver.GetConfig(c).AddPlugin(func(next plugin.Handler) plugin.Handler {
		var (
			zoneConfig = map[string]*file.Zone{}
			zoneSOA    dns.RR // SOA for negative responses (RFC 2308)
		)
		fs.WalkDir(embeddedZones, "internal/zones", func(path string, d fs.DirEntry, err error) error {
			if d.IsDir() {
				return nil
			}
			origin := d.Name() + "."
			log.Info(path)
			zoneFile, err := embeddedZones.Open(path)
			if err != nil {
				log.Fatalf("failed to open embedded zone %s: %v", path, err)
			}
			parsedZone, err := file.Parse(zoneFile, origin, d.Name(), 0)
			if err != nil {
				log.Fatalf("failed to parse zone: %v", err)
			}
			// The file plugin resolves an out-of-zone CNAME target (e.g. the
			// _acme-challenge CNAME to certificatemanager.goog) through Upstream.
			// Its own setup sets this, file.Parse doesn't: since CoreDNS 1.15 a
			// nil Upstream makes every non-CNAME query at such a name SERVFAIL.
			parsedZone.Upstream = upstream.New()
			zoneConfig[origin] = parsedZone

			// Extract SOA from this server block's zone for use in negative responses
			if origin == serverZone {
				if apex, apexErr := parsedZone.ApexIfDefined(); apexErr == nil && len(apex) > 0 {
					zoneSOA = apex[0] // SOA is first record
				}
			}
			return nil
		})
		filePlugin := file.File{
			Next: next,
			Zones: file.Zones{
				Z:     zoneConfig,
				Names: slices.Collect(maps.Keys(zoneConfig))},
		}

		// Initialize a Forwarder plugin we can use to handle out of zone cname->xxx lookups (using cloudflare)
		// Passed to nfd plugin to use selectively
		forwarder := forward.New()
		forwarder.Next = next
		forwarder.SetProxy(proxy.NewProxy("forward", "1.1.1.1:53", transport.DNS))

		nfdPlugin := &NfdPlugin{
			Next:      filePlugin,
			Forwarder: forwarder,
			NfdHandler: nfd.NewNfdRRHandler(
				algoClient,
				pluginCfg.registryID,
				pluginCfg.algoXyzIp,
				time.Duration(pluginCfg.cacheMins)*time.Minute,
				knownNames,
			),
			zoneSOA:    zoneSOA,
			zoneOrigin: dnsserver.GetConfig(c).Zone,
		}

		return nfdPlugin
	})

	return nil
}

type nfdPluginConfig struct {
	nodeUrl    string
	token      string
	registryID uint64
	algoXyzIp  string
	cacheMins  int
	indexerUrl string
}

func nfdParse(c *caddy.Controller) (*nfdPluginConfig, error) {
	var (
		node       string
		token      string
		registryID uint64 = defRegId
		algoXyzIp  string = defAlgoXyzIp
		cacheMins  int    = defCacheMinutes
		indexerUrl string
		err        error
	)

	c.Next()
	for c.NextBlock() {
		switch strings.ToLower(c.Val()) {
		case "node":
			args := c.RemainingArgs()
			if len(args) == 0 {
				return nil, c.Errf("invalid node; no value")
			}
			if len(args) > 1 {
				return nil, c.Errf("invalid node; multiple values")
			}
			node = args[0]
		case "token":
			args := c.RemainingArgs()
			if len(args) == 0 {
				return nil, c.Errf("invalid token; no value")
			}
			if len(args) > 1 {
				return nil, c.Errf("invalid token; multiple values")
			}
			token = args[0]
		case "indexer":
			args := c.RemainingArgs()
			if len(args) == 0 {
				return nil, c.Errf("invalid indexer; no value")
			}
			if len(args) > 1 {
				return nil, c.Errf("invalid indexer; multiple values")
			}
			indexerUrl = args[0]
		case "algoxyzip":
			args := c.RemainingArgs()
			if len(args) == 0 {
				return nil, c.Errf("invalid algoxyzip; no value")
			}
			if len(args) > 1 {
				return nil, c.Errf("invalid algoxyzip; multiple values")
			}
			algoXyzIp = args[0]
			ip := net.ParseIP(algoXyzIp)
			if ip == nil || ip.To4() == nil {
				return nil, c.Errf("invalid algoxyzip; not a valid IPv4 address")
			}
		case "registryid":
			args := c.RemainingArgs()
			if len(args) == 0 {
				return nil, c.Errf("invalid registryid; no value")
			}
			if len(args) > 1 {
				return nil, c.Errf("invalid registryid; multiple values")
			}
			registryID, err = strconv.ParseUint(args[0], 10, 64)
			if err != nil {
				return nil, c.Errf("invalid integer value for registry id")
			}
		case "cachemins":
			args := c.RemainingArgs()
			if len(args) == 0 {
				return nil, c.Errf("invalid cachemins; no value")
			}
			if len(args) > 1 {
				return nil, c.Errf("invalid cachemins; multiple values")
			}
			cacheMins, err = strconv.Atoi(args[0])
			if err != nil {
				return nil, c.Errf("invalid integer value for cache minutes")
			}
		default:
			return nil, c.Errf("unknown value %v", c.Val())
		}
	}
	if node == "" {
		return nil, c.Errf("no node")
	}
	log.Infof(
		"node: %s, registryID: %d, algoXyzIp: %s, cacheMins: %d, indexer: %q",
		node,
		registryID,
		algoXyzIp,
		cacheMins,
		indexerUrl,
	)
	return &nfdPluginConfig{
		nodeUrl:    node,
		token:      token,
		registryID: registryID,
		algoXyzIp:  algoXyzIp,
		cacheMins:  cacheMins,
		indexerUrl: indexerUrl,
	}, nil
}

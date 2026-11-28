/*
 * Copyright (c) 2026. TxnLab Inc.
 * All Rights reserved.
 */

package main

import (
	"testing"

	"github.com/coredns/caddy"
	"github.com/coredns/coredns/core/dnsserver"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serverCorefile is the production algo.xyz server block minus the parts that
// reach the network or bind fixed ports. Queries tested here are answered from
// the embedded zone, so the node is never contacted.
const serverCorefile = `algo.xyz:0 {
	rewrite stop {
		name regex (.*)\.algo\.xyz {1}.algo
		answer name (.*)\.algo {1}.algo.xyz
	}
	nfd {
		node http://127.0.0.1:1
	}
}`

type corefileInput string

func (c corefileInput) Body() []byte       { return []byte(c) }
func (c corefileInput) Path() string       { return "Corefile" }
func (c corefileInput) ServerType() string { return "dns" }

// TestEmbeddedZoneOutOfZoneCNAME runs the plugin chain in a real server, which
// the file plugin needs to resolve a CNAME target outside its zones. The
// _acme-challenge CNAME is how Certificate Manager renews the algo.xyz cert: it
// asks for TXT and must get the CNAME with NOERROR, not SERVFAIL.
func TestEmbeddedZoneOutOfZoneCNAME(t *testing.T) {
	caddy.Quiet = true
	dnsserver.Quiet = true
	instance, err := caddy.Start(corefileInput(serverCorefile))
	require.NoError(t, err)
	t.Cleanup(func() { instance.Stop() })
	addr := instance.Servers()[0].LocalAddr().String()

	const target = "ad18d7ed-b148-4c81-80fc-42b5510aaaae.10.authorize.certificatemanager.goog."
	for _, qtype := range []uint16{dns.TypeTXT, dns.TypeA, dns.TypeCNAME} {
		t.Run(dns.TypeToString[qtype], func(t *testing.T) {
			req := new(dns.Msg)
			req.SetQuestion("_acme-challenge.algo.xyz.", qtype)
			resp, err := dns.Exchange(req, addr)
			require.NoError(t, err)

			assert.Equal(t, dns.RcodeToString[dns.RcodeSuccess], dns.RcodeToString[resp.Rcode])
			require.NotEmpty(t, resp.Answer)
			cname, ok := resp.Answer[0].(*dns.CNAME)
			require.True(t, ok, "expected CNAME first, got %s", resp.Answer[0])
			assert.Equal(t, "_acme-challenge.algo.xyz.", cname.Hdr.Name)
			assert.Equal(t, target, cname.Target)
		})
	}
}

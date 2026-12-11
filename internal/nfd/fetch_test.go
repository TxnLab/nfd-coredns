/*
 * Copyright (c) 2025-2026. TxnLab Inc.
 * All Rights reserved.
 */

package nfd

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/algorand/go-algorand-sdk/v2/client/v2/algod"
	"github.com/algorand/go-algorand-sdk/v2/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// FindNFDAppIDByName may fall back from the V2 registry box to the V1 LSIG account only
// on a definitive 404. Any other V2 failure must surface as an error: otherwise a V2
// NFD's genuine V1 404 is cached as not-found and the NFD answers NXDOMAIN.
func TestFindNFDAppIDByName_FallbackOnlyOn404(t *testing.T) {
	v2Box := make([]byte, 16)
	binary.BigEndian.PutUint64(v2Box[8:], 4242)

	tests := []struct {
		name        string
		boxStatus   int // registry box response
		acctStatus  int // V1 account response
		wantAppID   uint64
		wantErrIs   error
		wantErr     bool
		wantV1Calls int32
	}{
		{name: "V2 box found", boxStatus: 200, wantAppID: 4242},
		{name: "no box, no V1 account: not found", boxStatus: 404, acctStatus: 404, wantErrIs: ErrNfdNotFound, wantV1Calls: 1},
		{name: "no box, V1 lookup fails: error, not not-found", boxStatus: 404, acctStatus: 500, wantErr: true, wantV1Calls: 1},
		{name: "box lookup 500: error, no V1 fallback", boxStatus: 500, wantErr: true},
		{name: "box lookup 429: error, no V1 fallback", boxStatus: 429, wantErr: true},
		{name: "box lookup 400: error, no V1 fallback", boxStatus: 400, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var v1Calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/box"):
					if tt.boxStatus != 200 {
						http.Error(w, `{"message":"box says `+strconv.Itoa(tt.boxStatus)+`"}`, tt.boxStatus)
						return
					}
					writeJSON(w, map[string]any{"name": "", "round": 1, "value": base64.StdEncoding.EncodeToString(v2Box)})
				case strings.Contains(r.URL.Path, "/v2/accounts/"):
					v1Calls.Add(1)
					http.Error(w, `{"message":"account lookup"}`, tt.acctStatus)
				default:
					http.Error(w, "unexpected "+r.URL.Path, http.StatusTeapot)
				}
			}))
			defer srv.Close()
			client, err := algod.MakeClient(srv.URL, "token")
			require.NoError(t, err)
			f := &nfdFetcher{Client: client, RegistryId: 760937186}

			appID, err := f.FindNFDAppIDByName(context.Background(), "patrick.algo")
			switch {
			case tt.wantErrIs != nil:
				require.ErrorIs(t, err, tt.wantErrIs)
			case tt.wantErr:
				require.Error(t, err)
				assert.NotErrorIs(t, err, ErrNfdNotFound, "a transient failure must never read as not-found")
			default:
				require.NoError(t, err)
				assert.Equal(t, tt.wantAppID, appID)
			}
			assert.Equal(t, tt.wantV1Calls, v1Calls.Load())
		})
	}
}

func TestIsContractVersionAtLeast(t *testing.T) {
	tests := []struct {
		name     string
		version  string
		major    int
		minor    int
		expected bool
	}{
		{
			name:     "3.0 >= 2.1",
			version:  "3.0",
			major:    2,
			minor:    1,
			expected: true,
		},
		{
			name:     "2.1 >= 2.1",
			version:  "2.1",
			major:    2,
			minor:    1,
			expected: true,
		},
		{
			name:     "2.0 < 2.1",
			version:  "2.0",
			major:    2,
			minor:    1,
			expected: false,
		},
		{
			name:     "1.9 < 2.1",
			version:  "1.9",
			major:    2,
			minor:    1,
			expected: false,
		},
		{
			name:     "empty version",
			version:  "",
			major:    3,
			minor:    0,
			expected: false,
		},
		{
			name:     "3.5 >= 3.0",
			version:  "3.5",
			major:    3,
			minor:    0,
			expected: true,
		},
		{
			name:     "3.0 >= 3.0",
			version:  "3.0",
			major:    3,
			minor:    0,
			expected: true,
		},
		{
			name:     "2.9 < 3.0",
			version:  "2.9",
			major:    3,
			minor:    0,
			expected: false,
		},
		{
			name:     "invalid version string",
			version:  "abc",
			major:    1,
			minor:    0,
			expected: false,
		},
		{
			name:     "version with patch",
			version:  "3.1.2",
			major:    3,
			minor:    0,
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsContractVersionAtLeast(tt.version, tt.major, tt.minor)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestIsNFdExpired(t *testing.T) {
	tests := []struct {
		name     string
		props    Properties
		expected bool
	}{
		{
			name: "no expiration time",
			props: Properties{
				Internal: map[string]string{},
			},
			expected: false,
		},
		{
			name: "zero expiration time",
			props: Properties{
				Internal: map[string]string{"expirationTime": "0"},
			},
			expected: false,
		},
		{
			name: "future expiration",
			props: Properties{
				Internal: map[string]string{
					"expirationTime": formatTimestamp(time.Now().Add(time.Hour).Unix()),
				},
			},
			expected: false,
		},
		{
			name: "past expiration",
			props: Properties{
				Internal: map[string]string{
					"expirationTime": formatTimestamp(time.Now().Add(-time.Hour).Unix()),
				},
			},
			expected: true,
		},
		{
			name: "invalid expiration time",
			props: Properties{
				Internal: map[string]string{"expirationTime": "invalid"},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsNFdExpired(tt.props)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestIsNfdOwned(t *testing.T) {
	// Generate a test account for NFD app address calculation
	nfdAppId := uint64(12345678)
	nfdAppAddress := crypto.GetApplicationAddress(nfdAppId).String()

	tests := []struct {
		name     string
		nfdAppId uint64
		props    Properties
		expected bool
	}{
		{
			name:     "owned - no sell amount, different owner",
			nfdAppId: nfdAppId,
			props: Properties{
				Internal: map[string]string{
					"sellamt": "0",
					"owner":   "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAY5HFKQ",
				},
			},
			expected: true,
		},
		{
			name:     "not owned - has sell amount",
			nfdAppId: nfdAppId,
			props: Properties{
				Internal: map[string]string{
					"sellamt": "1000000",
					"owner":   "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAY5HFKQ",
				},
			},
			expected: false,
		},
		{
			name:     "not owned - owner is nfd app address",
			nfdAppId: nfdAppId,
			props: Properties{
				Internal: map[string]string{
					"sellamt": "0",
					"owner":   nfdAppAddress,
				},
			},
			expected: false,
		},
		{
			name:     "owned - empty sellamt treated as 0",
			nfdAppId: nfdAppId,
			props: Properties{
				Internal: map[string]string{
					"owner": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAY5HFKQ",
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsNfdOwned(tt.nfdAppId, tt.props)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestHasDnsRecords(t *testing.T) {
	tests := []struct {
		name     string
		dnsVal   string
		expected bool
	}{
		{name: "empty", dnsVal: "", expected: false},
		{name: "whitespace only", dnsVal: "   ", expected: false},
		{name: "empty list", dnsVal: "[]", expected: false},
		{name: "empty list with inner space", dnsVal: "[ ]", expected: false},
		{name: "empty list with outer space", dnsVal: " [] ", expected: false},
		{name: "json null", dnsVal: "null", expected: false},
		{name: "one record", dnsVal: `[{"name":"@","type":"a","rrData":["1.2.3.4"]}]`, expected: true},
		{name: "malformed json", dnsVal: "{bad", expected: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, hasDnsRecords(tt.dnsVal))
		})
	}
}

func TestApplyDnsPlaceholder(t *testing.T) {
	const (
		nfdAppId  = uint64(12345678)
		owner     = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAY5HFKQ"
		algoXyzIp = "10.1.2.3"
		record    = `[{"name":"@","type":"cname","rrData":["example.com."]}]`
	)
	placeholder := `[ {"name":"@","type": "a","rrData": ["` + algoXyzIp + `"]} ]`
	nfdAppAddress := crypto.GetApplicationAddress(nfdAppId).String()
	fetcher := &nfdFetcher{AlgoXyzIp: algoXyzIp}
	future := formatTimestamp(time.Now().Add(time.Hour).Unix())
	past := formatTimestamp(time.Now().Add(-time.Hour).Unix())

	tests := []struct {
		name        string
		internal    map[string]string
		dns         *string
		blueskydid  string
		expectedDns string
		expectedErr error
	}{
		{name: "v3 owned, dns absent", internal: map[string]string{"ver": "3.11"}, expectedDns: placeholder},
		{name: "v3 owned, dns empty list", internal: map[string]string{"ver": "3.11"}, dns: new("[]"), expectedDns: placeholder},
		{name: "v3 owned, dns null", internal: map[string]string{"ver": "3.11"}, dns: new("null"), expectedDns: placeholder},
		{name: "v3 owned, dns record kept", internal: map[string]string{"ver": "3.11"}, dns: new(record), expectedDns: record},
		{name: "v3 owned, empty list with blueskydid", internal: map[string]string{"ver": "3.11"}, dns: new("[]"), blueskydid: "did:plc:abc", expectedDns: placeholder},
		{name: "v3 expired, dns record ignored", internal: map[string]string{"ver": "3.11", "expirationTime": past}, dns: new(record), expectedDns: placeholder},
		{name: "v3 unexpired, dns record kept", internal: map[string]string{"ver": "3.11", "expirationTime": future}, dns: new(record), expectedDns: record},
		{name: "v3 for sale, dns record ignored", internal: map[string]string{"ver": "3.11", "sellamt": "1000000"}, dns: new(record), expectedDns: placeholder},
		{name: "v3 owned by own app account, dns record ignored", internal: map[string]string{"ver": "3.11", "owner": nfdAppAddress}, dns: new(record), expectedDns: placeholder},
		{name: "v3.0 owned, dns record kept", internal: map[string]string{"ver": "3.0"}, dns: new(record), expectedDns: record},
		{name: "v2 expired, dns record ignored not incompatible", internal: map[string]string{"ver": "2.12", "expirationTime": past}, dns: new(record), expectedDns: placeholder},
		{name: "v2 for sale, dns record ignored not incompatible", internal: map[string]string{"ver": "2.12", "sellamt": "1000000"}, dns: new(record), expectedDns: placeholder},
		{name: "v2 owned, dns empty list", internal: map[string]string{"ver": "2.12"}, dns: new("[]"), expectedDns: placeholder},
		{name: "v2 owned, dns record incompatible", internal: map[string]string{"ver": "2.12"}, dns: new(record), expectedErr: ErrNFdIncompatible},
		{name: "v2 owned, blueskydid incompatible", internal: map[string]string{"ver": "2.12"}, dns: new("[]"), blueskydid: "did:plc:abc", expectedErr: ErrNFdIncompatible},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			props := Properties{
				Internal:    map[string]string{"owner": owner},
				UserDefined: map[string]string{},
				Verified:    map[string]string{},
			}
			maps.Copy(props.Internal, tt.internal)
			if tt.dns != nil {
				props.UserDefined["dns"] = *tt.dns
			}
			if tt.blueskydid != "" {
				props.Verified["blueskydid"] = tt.blueskydid
			}

			result, err := fetcher.applyDnsPlaceholder(nfdAppId, props)
			if tt.expectedErr != nil {
				assert.ErrorIs(t, err, tt.expectedErr)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedDns, result.UserDefined["dns"])
			assert.Equal(t, tt.blueskydid, result.Verified["blueskydid"])
		})
	}
}

func TestMergeNFDProperties(t *testing.T) {
	tests := []struct {
		name     string
		input    map[string]string
		expected map[string]string
	}{
		{
			name:     "empty map",
			input:    map[string]string{},
			expected: map[string]string{},
		},
		{
			name: "no split keys",
			input: map[string]string{
				"bio":   "Hello",
				"email": "test@example.com",
			},
			expected: map[string]string{
				"bio":   "Hello",
				"email": "test@example.com",
			},
		},
		{
			name: "split keys merged",
			input: map[string]string{
				"bio_00": "Hello ",
				"bio_01": "World",
			},
			expected: map[string]string{
				"bio": "Hello World",
			},
		},
		{
			name: "multiple split key groups",
			input: map[string]string{
				"bio_00":     "Bio ",
				"bio_01":     "text",
				"address_00": "123 ",
				"address_01": "Main St",
			},
			expected: map[string]string{
				"bio":     "Bio text",
				"address": "123 Main St",
			},
		},
		{
			name: "mixed split and non-split",
			input: map[string]string{
				"bio_00": "Hello ",
				"bio_01": "World",
				"email":  "test@example.com",
			},
			expected: map[string]string{
				"bio":   "Hello World",
				"email": "test@example.com",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := MergeNFDProperties(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestFetchAlgoAddressesFromPackedValue(t *testing.T) {
	// Create a valid 32-byte Algorand address
	testAccount := crypto.GenerateAccount()
	testAddr := testAccount.Address

	// Create a zero address (32 zero bytes)
	var zeroAddr [32]byte

	tests := []struct {
		name        string
		data        []byte
		expected    []string
		expectError bool
	}{
		{
			name:        "empty data",
			data:        []byte{},
			expected:    nil,
			expectError: false,
		},
		{
			name:        "invalid length (not multiple of 32)",
			data:        make([]byte, 33),
			expected:    nil,
			expectError: true,
		},
		{
			name:        "single valid address",
			data:        testAddr[:],
			expected:    []string{testAddr.String()},
			expectError: false,
		},
		{
			name:        "single zero address (skipped)",
			data:        zeroAddr[:],
			expected:    nil,
			expectError: false,
		},
		{
			name:        "multiple addresses with one zero",
			data:        append(testAddr[:], zeroAddr[:]...),
			expected:    []string{testAddr.String()},
			expectError: false,
		},
		{
			name:        "two valid addresses",
			data:        append(testAddr[:], testAddr[:]...),
			expected:    []string{testAddr.String(), testAddr.String()},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := FetchAlgoAddressesFromPackedValue(tt.data)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

func TestGetRegistryBoxNameForNFD(t *testing.T) {
	// The function should return a SHA256 hash of "name/" + nfdName
	tests := []struct {
		name    string
		nfdName string
	}{
		{
			name:    "simple name",
			nfdName: "patrick.algo",
		},
		{
			name:    "segment name",
			nfdName: "foo.patrick.algo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := GetRegistryBoxNameForNFD(tt.nfdName)
			// Should always return 32 bytes (SHA256 hash length)
			assert.Len(t, result, 32)
		})
	}
}

func TestIsNFdExpiredWithRealTimestamps(t *testing.T) {
	futureTime := time.Now().Add(time.Hour).Unix()
	pastTime := time.Now().Add(-time.Hour).Unix()

	tests := []struct {
		name     string
		props    Properties
		expected bool
	}{
		{
			name: "future expiration - not expired",
			props: Properties{
				Internal: map[string]string{
					"expirationTime": formatTimestamp(futureTime),
				},
			},
			expected: false,
		},
		{
			name: "past expiration - expired",
			props: Properties{
				Internal: map[string]string{
					"expirationTime": formatTimestamp(pastTime),
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsNFdExpired(tt.props)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func formatTimestamp(t int64) string {
	return strconv.FormatInt(t, 10)
}

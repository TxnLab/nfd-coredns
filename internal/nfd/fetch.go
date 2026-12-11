/*
 * Copyright (c) 2024-2026. TxnLab Inc.
 * All Rights reserved.
 */

package nfd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/algorand/go-algorand-sdk/v2/client/v2/algod"
	"github.com/algorand/go-algorand-sdk/v2/client/v2/common"
	"github.com/algorand/go-algorand-sdk/v2/client/v2/common/models"
	"github.com/algorand/go-algorand-sdk/v2/crypto"
	"github.com/algorand/go-algorand-sdk/v2/types"
	"github.com/mailgun/holster/v4/syncutil"

	"github.com/coredns/coredns/plugin/pkg/log"
)

var (
	ErrNfdNotFound     = errors.New("nfd not found")
	ErrNFdIncompatible = errors.New("nfd incompatible")
	ErrNfdExpired      = errors.New("nfd expired")
	ErrNfdNotOwned     = errors.New("nfd not owned")
)

type NfdFetcher interface {
	FetchNfdDnsVals(ctx context.Context, names []string) (map[string]Properties, error)
}
type nfdFetcher struct {
	Client     *algod.Client
	RegistryId uint64
	AlgoXyzIp  string
}

func newNfdFetcher(client *algod.Client, registryID uint64, algoXyzIp string) NfdFetcher {
	return &nfdFetcher{Client: client, RegistryId: registryID, AlgoXyzIp: algoXyzIp}
}

type Properties struct {
	Internal    map[string]string `json:"internal"`
	UserDefined map[string]string `json:"userDefined"`
	Verified    map[string]string `json:"verified"`
}

// FetchNfdDnsVals retrieves DNS and URL properties for a list of NFD names in parallel, returning a map of results.
// It queries the NFD App ID by name and fetches specific properties for each NFD, using goroutines for efficiency.
// If all names result in `ErrNfdNotFound`, the function returns this error; otherwise, it returns a map of found values.
func (n *nfdFetcher) FetchNfdDnsVals(ctx context.Context, names []string) (map[string]Properties, error) {
	var (
		wg     syncutil.WaitGroup
		lock   sync.Mutex
		retMap = map[string]Properties{}
	)

	for _, name := range names {
		wg.Run(func(val interface{}) error {
			name := val.(string)
			nfdId, err := n.FindNFDAppIDByName(ctx, name)
			if err != nil {
				return err
			}
			props, err := n.FetchNFD(ctx, nfdId, false, []string{"u.dns", "v.blueskydid"})
			if err != nil {
				return err
			}

			lock.Lock()
			retMap[name] = props
			lock.Unlock()

			return nil
		}, name)
	}
	errs := wg.Wait()
	if errs != nil {
		// return ErrNfdNotFound only if ALL errs are ErrNfdNotFound
		for _, err := range errs {
			if !errors.Is(err, ErrNfdNotFound) {
				return nil, err
			}
		}
		// all errors were not found
		if len(errs) == len(names) {
			return nil, ErrNfdNotFound
		}
		// some were found
	}
	return retMap, nil
}

func (n *nfdFetcher) FetchNFD(ctx context.Context, nfdId uint64, internalOnly bool, propertyList []string) (Properties, error) {
	// Load the global state of this application
	appData, err := n.Client.GetApplicationByID(nfdId).Do(ctx)
	if err != nil {
		return Properties{}, err
	}
	var boxData map[string][]byte
	if !internalOnly {
		// Now load all the box data (V2) in parallel
		boxData, err = n.GetApplicationBoxes(ctx, nfdId, propertyList)
		if err != nil {
			return Properties{}, err
		}
	}
	// Fetch everything into key/value map...
	properties := FetchAllStateAsNFDProperties(appData.Params.GlobalState, boxData)
	// ...then merge properties like bio_00, bio_01, into 'bio' (which should only be in user-defined not verified)
	// verified won't be that long - but once v2 it'll all be in single values
	properties.UserDefined = MergeNFDProperties(properties.UserDefined)

	return n.applyDnsPlaceholder(nfdId, properties)
}

// applyDnsPlaceholder enforces the v3 requirement for explicit dns/blueskydid properties and
// replaces the dns property with a single apex A record pointing at AlgoXyzIp when the NFD is
// expired, not owned, or has no dns records of its own.
func (n *nfdFetcher) applyDnsPlaceholder(nfdId uint64, properties Properties) (Properties, error) {
	// If v3 and expired, or if for sale - just treat as old-school redirect to home page and that's it.
	shouldIgnoreProps := IsNFdExpired(properties) || !IsNfdOwned(nfdId, properties)
	hasExplicitProps := hasDnsRecords(properties.UserDefined["dns"]) || properties.Verified["blueskydid"] != ""
	if !shouldIgnoreProps && hasExplicitProps {
		// Must be v3 for dns / blueskydid support
		if !IsContractVersionAtLeast(properties.Internal["ver"], 3, 0) {
			log.Debugf("NFD %d is v%s but w/ dns or blueskydid val, flagging incompatible", nfdId, properties.Internal["ver"])
			return Properties{}, ErrNFdIncompatible
		}
	}
	if shouldIgnoreProps || !hasDnsRecords(properties.UserDefined["dns"]) {
		// expired, not owned, or.. doesn't have explicit dns etc records
		// do old school url handling by composing fake DNS record so we just return A record of the name itself.
		// ie: patrick.algo.xyz -> turns into A address of algo.xyz service (can be changed via corefile config block)
		properties.UserDefined["dns"] = fmt.Sprintf(`[ {"name":"@","type": "a","rrData": ["%s"]} ]`, n.AlgoXyzIp)
		return properties, nil
	}

	return properties, nil
}

func (n *nfdFetcher) FindNFDAppIDByName(ctx context.Context, nfdName string) (uint64, error) {
	// First, try to resolve via V2
	boxValue, err := n.Client.GetApplicationBoxByName(n.RegistryId, GetRegistryBoxNameForNFD(nfdName)).Do(ctx)
	if err == nil {
		// The box data is stored as
		// {ASA ID}{APP ID} - packed 64-bit ints
		if len(boxValue.Value) != 16 {
			return 0, fmt.Errorf("box data is invalid - length:%d but should be 16 for nfd name:%s", len(boxValue.Value), nfdName)
		}
		// asaID := binary.BigEndian.Uint64(boxValue.Value[0:8])
		appID := binary.BigEndian.Uint64(boxValue.Value[8:])
		return appID, nil
	}
	// Only a definitive 404 means "no V2 registry box". Any other failure (429, 5xx,
	// timeout) must surface as an error: falling through to V1 would turn it into the V1
	// lookup's genuine 404 for a V2 name, and a real NFD would be negatively cached as
	// NXDOMAIN for a whole cachemins period (gotcha 13).
	if !isNotFound(err) {
		return 0, fmt.Errorf("registry box lookup for nfd name:%s: %w", nfdName, err)
	}
	// ============
	// fall back to V1 approach
	// Read the local state for our registry SC from this specific account
	nameLSIG, _ := GetNFDSigNameLSIG(nfdName, n.RegistryId)
	address, _ := nameLSIG.Address()
	account, err := n.Client.AccountApplicationInformation(address.String(), n.RegistryId).Do(ctx)
	if err != nil {
		if isNotFound(err) {
			return 0, ErrNfdNotFound
		}
		return 0, fmt.Errorf("failed to get account data for account:%s : %w", address, err)
	}
	// We found our registry contract in the local state of the account
	nfdAppID, _ := FetchBToIFromState(account.AppLocalState.KeyValue, "i.appid")
	if nfdAppID == 0 {
		return 0, ErrNfdNotFound
	}
	return nfdAppID, nil
}

// maxBoxPages bounds the pagination loop in GetApplicationBoxes. An NFD has a few dozen
// boxes at most; this only guards against a server that keeps handing back a next-token.
const maxBoxPages = 100

// GetApplicationBoxes returns the values of the app's boxes, limited to propertyList when
// it is non-nil. Names and values come back together (include=values), so this costs one
// algod round trip per page instead of a listing call plus one call per box. Requesting
// values puts the endpoint in pagination mode, where the server caps each response's
// size: follow next-token, pinning every later page to the first page's round so the set
// is read from a single block.
func (n *nfdFetcher) GetApplicationBoxes(ctx context.Context, appID uint64, propertyList []string) (map[string][]byte, error) {
	boxData := map[string][]byte{}
	var (
		next  string
		round uint64
	)
	for page := 0; ; page++ {
		if page == maxBoxPages {
			return nil, fmt.Errorf("box listing for app %d exceeded %d pages", appID, maxBoxPages)
		}
		req := n.Client.GetApplicationBoxes(appID).Include([]string{"values"})
		if next != "" {
			req = req.Next(next).Round(round)
		}
		resp, err := req.Do(ctx)
		if err != nil {
			return nil, fmt.Errorf("unable to retrieve boxes for app %d: %w", appID, err)
		}
		if page == 0 {
			round = resp.Round
		}
		for _, box := range resp.Boxes {
			if propertyList != nil && !slices.Contains(propertyList, string(box.Name)) {
				continue
			}
			boxData[string(box.Name)] = box.Value
		}
		if resp.NextToken == "" {
			return boxData, nil
		}
		next = resp.NextToken
	}
}

// isNotFound reports whether err is algod's HTTP 404, which the SDK returns as
// common.NotFound. Matching the type, not "404" in the message text, keeps an unrelated
// error that happens to contain those digits from reading as not-found.
func isNotFound(err error) bool {
	var nf common.NotFound
	return errors.As(err, &nf)
}

func GetRegistryBoxNameForNFD(nfdName string) []byte {
	hash := sha256.Sum256([]byte("name/" + nfdName))
	return hash[:]
}

func getLookupLSIG(prefixBytes, lookupBytes string, registryAppID uint64) (crypto.LogicSigAccount, error) {
	/*
		#pragma version 5
		intcblock 1
		pushbytes 0x0102030405060708
		btoi
		store 0
		txn ApplicationID
		load 0
		==
		txn TypeEnum
		pushint 6
		==
		&&
		txn OnCompletion
		intc_0 // 1
		==
		txn OnCompletion
		pushint 0
		==
		||
		&&
		bnz label1
		err
		label1:
		intc_0 // 1
		return
		bytecblock "xxx"
	*/
	sigLookupByteCode := []byte{
		0x05, 0x20, 0x01, 0x01, 0x80, 0x08, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06,
		0x07, 0x08, 0x17, 0x35, 0x00, 0x31, 0x18, 0x34, 0x00, 0x12, 0x31, 0x10,
		0x81, 0x06, 0x12, 0x10, 0x31, 0x19, 0x22, 0x12, 0x31, 0x19, 0x81, 0x00,
		0x12, 0x11, 0x10, 0x40, 0x00, 0x01, 0x00, 0x22, 0x43, 0x26, 0x01,
	}
	contractSlice := sigLookupByteCode[6:14]
	if !reflect.DeepEqual(contractSlice, []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}) {
		return crypto.LogicSigAccount{}, errors.New("Lookup template doesn't match expectation")
	}
	// Bytes 6-13 [0-index] with 0x01-0x08 placeholders is where we put the Registry Contract App ID bytes in big-endian
	binary.BigEndian.PutUint64(contractSlice, registryAppID)

	// We then 'append' the bytes of the prefix + lookup to the end in a bytecblock chunk
	// ie: name/patrick.algo, or address/RXZRFW26WYHFV44APFAK4BEMU3P54OBK47LCAZQJPXOTZ4AZPSFDAKLIQY
	// - the 0x26 0x01 at end of sigLookupByteCode is the bytecblock opcode and specifying a single value is being added

	// We write the uvarint length of our lookup bytes.. then append the bytes of that lookpup string..
	bytesToAppend := bytes.Join([][]byte{[]byte(prefixBytes), []byte(lookupBytes)}, nil)
	uvarIntBytes := make([]byte, binary.MaxVarintLen64)
	nBytes := binary.PutUvarint(uvarIntBytes, uint64(len(bytesToAppend)))
	composedBytecode := bytes.Join([][]byte{sigLookupByteCode, uvarIntBytes[:nBytes], bytesToAppend}, nil)

	logicSig, _ := crypto.MakeLogicSigAccountEscrowChecked(composedBytecode, [][]byte{})
	return logicSig, nil
}

func GetNFDSigNameLSIG(nfdName string, registryAppID uint64) (crypto.LogicSigAccount, error) {
	return getLookupLSIG("name/", nfdName, registryAppID)
}

// FetchBToIFromState fetches a specific key from application state - stored as big-endian 64-bit value
// Returns value,and whether it w found or not.
func FetchBToIFromState(appState []models.TealKeyValue, key string) (uint64, bool) {
	for _, kv := range appState {
		decodedKey, _ := base64.StdEncoding.DecodeString(kv.Key)
		if string(decodedKey) == key {
			if kv.Value.Type == 1 /* bytes */ {
				value, _ := base64.StdEncoding.DecodeString(kv.Value.Bytes)
				return binary.BigEndian.Uint64(value), true
			}
			return 0, false
		}
	}
	return 0, false
}

// RawPKAsAddress is simplified version of types.EncodeAddress and that returns Address type, not string verison.
func RawPKAsAddress(byteData []byte) types.Address {
	var addr types.Address
	copy(addr[:], []byte(byteData))
	return addr
}

// FetchAlgoAddressesFromPackedValue returns all non-zero Algorand 32-byte PKs encoded in a value (up to 3)
func FetchAlgoAddressesFromPackedValue(data []byte) ([]string, error) {
	if len(data)%32 != 0 {
		return nil, fmt.Errorf("data length %d is not a multiple of 32", len(data))
	}
	var algoAddresses []string
	// This is a caAlgo.X.as key (we read them in order because we sorted the keys) so we can append
	// safely and the order is preserved.
	for offset := 0; offset < len(data); offset += 32 {
		addr := RawPKAsAddress(data[offset : offset+32])
		if addr.IsZero() {
			continue
		}
		algoAddresses = append(algoAddresses, addr.String())
	}
	return algoAddresses, nil
}

// We need to be able to sort keys returned in global state by the decoded key name, so define an implementation
// of the Sort interface for the state key names.
type byKeyName []models.TealKeyValue

func (a byKeyName) Len() int      { return len(a) }
func (a byKeyName) Swap(i, j int) { a[i], a[j] = a[j], a[i] }
func (a byKeyName) Less(i, j int) bool {
	keyI, _ := base64.StdEncoding.DecodeString(a[i].Key)
	keyJ, _ := base64.StdEncoding.DecodeString(a[j].Key)
	return bytes.Compare(keyI, keyJ) == -1
}

func FetchAllStateAsNFDProperties(appState []models.TealKeyValue, boxData map[string][]byte) Properties {
	isStringPrintable := func(str string) bool {
		for _, strRune := range str {
			if !strconv.IsPrint(strRune) {
				return false
			}
		}
		return true
	}
	var (
		state = Properties{
			Internal:    map[string]string{},
			UserDefined: map[string]string{},
			Verified:    map[string]string{},
		}
		key           string
		valAsStr      string
		algoAddresses []string
	)
	// Some keys must be sorted to ensure proper ordering of decoding (v.caAlgo.0.as, v.caAlgo.1.as, .. for eg)
	sort.Sort(byKeyName(appState))

	processKeyAndVal := func(key string, valType uint64, intVal uint64, stringVal []byte) {
		switch valType {
		case 1: // bytes
			if strings.HasSuffix(key, ".as") { // caAlgo.##.as (sets of packed algorand addresses)
				addresses, err := FetchAlgoAddressesFromPackedValue(stringVal)
				if err != nil {
					valAsStr = err.Error()
					break
				}
				algoAddresses = append(algoAddresses, addresses...)
				// Don't set into the state map - just collect the addresses and we set them into a single caAlgo field
				// at the end, as a comma-delimited string.
				return
			} else if len(stringVal) == 32 && strings.HasSuffix(key, ".a") {
				// 32 bytes and key name has .a [algorand address] suffix - parse accordingly - strip suffix
				valAsStr = RawPKAsAddress(stringVal).String()
				key = strings.TrimSuffix(key, ".a")
			} else if len(stringVal) == 8 && !isStringPrintable(string(stringVal)) {
				// Assume it's a big-endian integer
				valAsStr = strconv.FormatUint(binary.BigEndian.Uint64(stringVal), 10)
			} else {
				valAsStr = string(stringVal)
			}
		case 2: // uint
			valAsStr = strconv.FormatUint(intVal, 10)
		default:
			valAsStr = "unknown"
		}
		switch key[0:2] {
		case "i.":
			state.Internal[key[2:]] = valAsStr
		case "u.":
			state.UserDefined[key[2:]] = valAsStr
		case "v.":
			state.Verified[key[2:]] = valAsStr
		}
	}

	for _, kv := range appState {
		rawKey, _ := base64.StdEncoding.DecodeString(kv.Key)
		key = string(rawKey)
		if kv.Value.Type == 1 {
			value, _ := base64.StdEncoding.DecodeString(kv.Value.Bytes)
			processKeyAndVal(key, kv.Value.Type, kv.Value.Uint, value)
		} else {
			processKeyAndVal(key, kv.Value.Type, kv.Value.Uint, nil)
		}
	}
	for key, val := range boxData {
		processKeyAndVal(key, 1, 0, val)
	}
	if len(algoAddresses) > 0 {
		state.Verified["caAlgo"] = strings.Join(algoAddresses, ",")
	}
	return state
}

// MergeNFDProperties - take a set of 'split' values spread across multiple keys
// like address_00, address_01 and merge into single address value, combining the
// values into single 'address'.
func MergeNFDProperties(properties map[string]string) map[string]string {
	var (
		mergedMap  = map[string]string{}
		fieldNames = make([]string, 0, len(properties))
		valAsStr   string
	)
	// Get key names, then sort..
	for key := range properties {
		fieldNames = append(fieldNames, key)
	}
	// Sort the keys so that keys like address_00, address_01, .. are in order...
	sort.Strings(fieldNames)
	for _, key := range fieldNames {
		valAsStr = string(properties[key])

		// If key ends in _{digit}{digit} then we combine into a single value as we read them (in order)
		if len(key) > 3 && key[len(key)-3] == '_' && unicode.IsDigit(rune(key[len(key)-2])) && unicode.IsDigit(rune(key[len(key)-1])) {
			// Chop off the _{digit}{digit} portion in the key.. leave the rest
			// This processing assumes just strings, ie, address_00, address_01, etc.
			key = key[:len(key)-3]
		}

		// See if the keyname is reused (via our _{digit} processing} and append to existing value if so
		if curVal, found := mergedMap[key]; found {
			mergedMap[key] = curVal + valAsStr
		} else {
			mergedMap[key] = valAsStr
		}
	}
	return mergedMap
}

var majMinReg = regexp.MustCompile(`^(?P<major>\d+)\.(?P<minor>\d+)`)

func IsContractVersionAtLeast(version string, major, minor int) bool {
	matches := majMinReg.FindStringSubmatch(version)
	if matches == nil || len(matches) != 3 {
		return false
	}
	var contractMajor, contractMinor int
	if val := matches[majMinReg.SubexpIndex("major")]; val != "" {
		contractMajor, _ = strconv.Atoi(val)
	}
	if val := matches[majMinReg.SubexpIndex("minor")]; val != "" {
		contractMinor, _ = strconv.Atoi(val)
	}
	if contractMajor > major || (contractMajor >= major && contractMinor >= minor) {
		return true
	}
	return false
}

func IsNFdExpired(props Properties) bool {
	intVal, _ := strconv.ParseUint(props.Internal["expirationTime"], 10, 64)
	if intVal == 0 {
		return false
	} else {
		var timeVal = time.Unix(int64(intVal), 0)
		return time.Now().UTC().After(timeVal)
	}
}

func IsNfdOwned(nfdAppId uint64, props Properties) bool {
	sellAmt, _ := strconv.ParseUint(props.Internal["sellamt"], 10, 64)
	if sellAmt != 0 {
		return false // for sale
	}
	nfdAccount := crypto.GetApplicationAddress(nfdAppId).String()
	if props.Internal["owner"] == nfdAccount {
		return false
	}
	return true
}

// hasDnsRecords reports whether the dns property holds at least one record. An empty value, or a
// JSON empty list / null (as the NFD dashboard saves a cleared custom-DNS editor), counts as no
// records so the NFD still gets the redirect placeholder rather than answering NXDOMAIN.
// Malformed JSON counts as records so it still surfaces as ErrInvalidDNSJson downstream.
func hasDnsRecords(dnsVal string) bool {
	dnsVal = strings.TrimSpace(dnsVal)
	if dnsVal == "" {
		return false
	}
	var records []json.RawMessage
	if err := json.Unmarshal([]byte(dnsVal), &records); err == nil && len(records) == 0 {
		return false
	}
	return true
}

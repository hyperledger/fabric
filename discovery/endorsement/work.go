/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package endorsement

import (
	"encoding/binary"
	"math"

	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	"github.com/hyperledger/fabric/common/chaincode"
	"github.com/hyperledger/fabric/common/policies"
	"github.com/hyperledger/fabric/common/policies/inquire"
	"github.com/hyperledger/fabric/internal/pkg/comm"
	"github.com/pkg/errors"
)

// RequestWorkLimit bounds the work of answering one discovery request, or one call of the analyzer
// made outside of a request, in the units of inquire.Budget: the power of two at least twice the
// largest request measured, a Java SDK request for 50 chaincodes with the MAJORITY of 15 organizations.
const RequestWorkLimit = 1 << 34

// Costs, in the units of inquire.Budget, of the steps the analyzer charges besides inquiry and merging.
const (
	interestWork     = 1 << 17 // an interest or a filter, besides what it computes: 11 KB and 16 us measured
	callWork         = 1024    // visiting a chaincode call, besides its names
	keyByteWork      = 16      // a byte of the names of a call, which its visit copies into a key
	visitNameWork    = 128     // a collection name of a call, besides its bytes, and the length that precedes it in the key
	distinctNameWork = 2048    // a collection name of a call that a new lookup sets apart from repeated ones
	nameWork         = 1 << 12 // a collection name that a lookup looks up, besides its bytes
	nameByteWork     = 128     // a byte of a collection name that a lookup looks up, which it copies several times
	lookupWork       = 1 << 16 // looking up the metadata or the policies of a chaincode, besides their bytes
	policyByteWork   = 256     // a byte of a policy a lookup returns, which it may have converted from the channel's policies
	configWork       = 1024    // a collection config of a chaincode a lookup returns
	evaluationWork   = 1 << 17 // checking whether a peer identity satisfies a principal
	visitWork        = 16      // visiting a peer, a chaincode or a principal while filtering
	layoutWork       = 4096    // a layout, besides its groups
	groupWork        = 1024    // a group of a layout or a peer of a group
	// principalByteWork is a byte of a principal that groups copy and hash, and the graph of peers copies.
	principalByteWork = 32
)

// ResponseLimit returns how many bytes the response of one request may take when the peer sends messages
// of at most maxSendMsgSize bytes, or of gRPC's default if it is not positive, so that a response too
// large to send fails before its results are built.
func ResponseLimit(maxSendMsgSize int) uint64 {
	if maxSendMsgSize <= 0 {
		maxSendMsgSize = comm.DefaultMaxSendMsgSize
	}
	return uint64(maxSendMsgSize)
}

// Work is the work of one request: the budget it is charged to, the principal sets of the policies it
// has inquired, and the principals it has checked peer identities against, which its interests share.
type Work struct {
	budget *inquire.Budget
	// done, when closed, stops the work, and its waits for that of others.
	done       <-chan struct{}
	families   map[string]inquire.ComparablePrincipalSets
	evaluators map[string]*memoizedEvaluator
	lookups    map[string]*lookup
	// definitions holds the definitions of lscc by channel and chaincode, which are read from the ledger.
	definitions map[string]*chaincode.Metadata
	views       views
	response    uint64
	// responseLimit is the bytes the response may take.
	responseLimit uint64
}

// lookup is what was looked up for the calls of a request to a chaincode with the same collection names.
type lookup struct {
	names []string
	// units is the work of a lookup of the names. Once the metadata shows the policies it holds, it
	// includes their conversion, which a lookup of the policies repeats.
	units       uint64
	hasMetadata bool
	metadata    *chaincode.Metadata
	collections principalSetsByCollectionName
	hasPolicies bool
	policies    []keyedPolicy
}

// NewWork returns the work of a request that may take limit units.
func NewWork(limit uint64) *Work {
	return &Work{
		budget:      inquire.NewBudget(limit),
		families:    make(map[string]inquire.ComparablePrincipalSets),
		evaluators:  make(map[string]*memoizedEvaluator),
		lookups:     make(map[string]*lookup),
		definitions: make(map[string]*chaincode.Metadata),
		// Set here, as gRPC's default is not a constant expression of this package.
		responseLimit: ResponseLimit(0),
	}
}

// call charges a visit of the chaincode call and returns the lookup of its chaincode and collection names
// on the channel, which the calls of the request with the same names share.
func (w *Work) call(channel string, call *peer.ChaincodeCall) (*lookup, error) {
	names := call.GetCollectionNames()
	size := 2*binary.MaxVarintLen64 + len(channel) + len(call.GetName())
	for _, name := range names {
		size += binary.MaxVarintLen64 + len(name)
	}
	if err := w.spend(uint64(size), keyByteWork); err != nil {
		return nil, err
	}
	if err := w.spend(uint64(len(names)), visitNameWork); err != nil {
		return nil, err
	}
	if err := w.budget.Spend(callWork); err != nil {
		return nil, err
	}
	// The key has the names as the call gives them, so that a repeated call is found without setting its names apart.
	key := make([]byte, 0, size)
	key = binary.AppendUvarint(key, uint64(len(channel)))
	key = append(key, channel...)
	key = binary.AppendUvarint(key, uint64(len(call.GetName())))
	key = append(key, call.GetName()...)
	for _, name := range names {
		key = binary.AppendUvarint(key, uint64(len(name)))
		key = append(key, name...)
	}
	if l, exists := w.lookups[string(key)]; exists {
		return l, nil
	}
	// The map keeps a copy of the key.
	if err := w.spend(uint64(len(names)), distinctNameWork); err != nil {
		return nil, err
	}
	if err := w.spend(uint64(len(key)), keyByteWork); err != nil {
		return nil, err
	}
	names, err := distinct(names, w.budget)
	if err != nil {
		return nil, err
	}
	l := &lookup{names: names, units: lookupWork}
	for _, name := range l.names {
		l.units += nameWork + nameByteWork*uint64(len(name))
	}
	w.lookups[string(key)] = l
	return l, nil
}

// metadata returns the metadata of the chaincode of the lookup, fetching it once per request.
func (w *Work) metadata(l *lookup, fetch chaincodeMetadataFetcher, channel, cc string) (*chaincode.Metadata, error) {
	if l.hasMetadata {
		return l.metadata, nil
	}
	l.hasMetadata = true
	if err := w.budget.Spend(l.units); err != nil {
		return nil, err
	}
	key := channel + "\x00" + cc
	var charged uint64
	// Collection names do not change what lscc has, except that its collections are read only if any are named.
	if md, read := w.definitions[key]; read && (md.CollectionsConfig != nil || len(l.names) == 0) {
		l.metadata = md
	} else {
		var err error
		l.metadata, err = fetch.MetadataWithin(w.done, func(configs, bytes int) error {
			units := satAdd(uint64(configs)*configWork, policyWork(uint64(bytes)))
			charged = satAdd(charged, units)
			return w.budget.Spend(units)
		}, channel, cc, l.names...)
		if err != nil || l.metadata == nil {
			return nil, err
		}
		if l.metadata.CollectionPolicies == nil {
			// Only the definitions of lscc have no collection policies.
			w.definitions[key] = l.metadata
		}
	}
	// The lookup of the policies decodes them, and the filter visits the configs.
	units := satAdd(policyWork(uint64(len(l.metadata.Policy))), uint64(len(l.metadata.CollectionsConfig.GetConfig()))*configWork)
	collections, err := w.collectionPoliciesWork(l.metadata.CollectionPolicies)
	if err != nil {
		return nil, err
	}
	units = satAdd(units, collections)
	l.units = satAdd(l.units, units)
	return l.metadata, w.budget.Spend(units - min(charged, units))
}

// collectionPoliciesWork is the work of the policies of the collections of a lookup. Collections with the
// same policy of the channel share its bytes, which are decoded once, and hashed for each collection.
func (w *Work) collectionPoliciesWork(policyByName map[string][]byte) (uint64, error) {
	var units uint64
	decoded := make(map[*byte]struct{})
	for _, policy := range policyByName {
		if err := w.budget.Spend(0); err != nil {
			return 0, err
		}
		if len(policy) == 0 {
			continue
		}
		units = satAdd(units, uint64(len(policy)))
		if _, exists := decoded[&policy[0]]; !exists {
			decoded[&policy[0]] = struct{}{}
			units = satAdd(units, policyWork(uint64(len(policy))))
		}
	}
	return units, nil
}

// policyWork is the work of fetching a policy of n bytes, which a lookup encodes and decodes. The metadata
// provider converts a policy of the channel once per config, and shares its encoding among the lookups.
func policyWork(n uint64) uint64 {
	if n >= 1<<32 {
		return math.MaxUint64
	}
	return policyByteWork * n
}

func satAdd(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

// policies returns the policies of the chaincode and the collections of the lookup, decoding them once per request.
func (w *Work) policies(l *lookup, metadata chaincodeMetadataFetcher, fetch policyFetcher, channel, cc string) ([]keyedPolicy, error) {
	if l.hasPolicies {
		return l.policies, nil
	}
	md, err := w.metadata(l, metadata, channel, cc)
	if err != nil || md == nil {
		return nil, err
	}
	l.hasPolicies = true
	if err := w.budget.Spend(l.units); err != nil {
		return nil, err
	}
	// Paid for above; an empty charge stops the decoding between policies.
	decoded, err := fetch.PoliciesByChaincode(func() error { return w.budget.Spend(0) }, md, l.names...)
	if err != nil {
		return nil, err
	}
	for _, policy := range decoded {
		kp := keyOf(policy)
		if err := w.spend(uint64(len(kp.key)), policyByteWork); err != nil {
			return nil, err
		}
		l.policies = append(l.policies, kp)
	}
	return l.policies, nil
}

// evaluator returns the memoized evaluator of the channel.
func (w *Work) evaluator(channel string, evaluator principalEvaluator) *memoizedEvaluator {
	me, exists := w.evaluators[channel]
	if !exists {
		me = newMemoizedEvaluator(evaluator, w.budget)
		w.evaluators[channel] = me
	}
	return me
}

// principalSets returns the principal sets of the policy, inquiring each policy content once per request.
func (w *Work) principalSets(policy policies.InquireablePolicy, key string, keyed bool) (inquire.ComparablePrincipalSets, error) {
	if keyed {
		if sets, exists := w.families[key]; exists {
			return sets, nil
		}
	}
	sets, err := inquire.SatisfiedByWithin(policy, w.budget)
	if err != nil {
		return nil, err
	}
	if keyed {
		w.families[key] = sets
	}
	return sets, nil
}

// StopOn stops the work at one of its next charges once done is closed, so that a client that is gone
// stops the work of a query as well as the queries after it.
func (w *Work) StopOn(done <-chan struct{}) {
	w.done = done
	w.budget.StopOn(done)
}

// LimitResponse sets the bytes the response may take, which is ResponseLimit(0) unless set.
func (w *Work) LimitResponse(bytes uint64) {
	w.responseLimit = bytes
}

// resultsLimit is the bytes results may take. A sixty-fourth of the response is left for the errors of
// the results that do not fit, so that the request still gets an answer to each of its queries.
func (w *Work) resultsLimit() uint64 {
	return w.responseLimit - w.responseLimit/64
}

// Respond charges bytes of a result of the request, and returns an error if they exceed what is left of
// the results limit.
func (w *Work) Respond(bytes uint64) error {
	if limit := w.resultsLimit(); bytes > limit-min(w.response, limit) {
		return errors.Errorf("the response exceeds the limit of %d bytes", limit)
	}
	w.response += bytes
	return nil
}

// ResponseMark returns the bytes of the response counted so far, to rewind to if the results counted after
// it are discarded.
func (w *Work) ResponseMark() uint64 {
	return w.response
}

// RewindResponse forgets the bytes counted after mark, of results that are not sent. The work spent on them
// stays spent.
func (w *Work) RewindResponse(mark uint64) {
	w.response = min(w.response, mark)
}

// RespondWithError charges bytes of an error result of the request, which may use all of the response
// limit, and returns an error if they exceed it.
func (w *Work) RespondWithError(bytes uint64) error {
	if bytes > w.responseLimit-min(w.response, w.responseLimit) {
		return errors.Errorf("the response exceeds the limit of %d bytes", w.responseLimit)
	}
	w.response += bytes
	return nil
}

// spend charges n times units to the budget of the work.
func (w *Work) spend(n, units uint64) error {
	if n != 0 && units > (1<<64-1)/n {
		return w.budget.Spend(1<<64 - 1)
	}
	return w.budget.Spend(n * units)
}

/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package common

import (
	"fmt"

	"github.com/hyperledger/fabric-protos-go-apiv2/gossip"
	"github.com/hyperledger/fabric-protos-go-apiv2/peer"
	gcommon "github.com/hyperledger/fabric/gossip/common"
)

// privdata_common holds types that are used both in privdata and mocks packages.
// needed in order to avoid cyclic dependencies

// DigKey defines a digest that
// specifies a specific hashed RWSet
type DigKey struct {
	TxId       string
	Namespace  string
	Collection string
	BlockSeq   uint64
	SeqInBlock uint64
}

// String describes the key in the form %+v printed before; the names come from transactions and peers.
func (key DigKey) String() string {
	return fmt.Sprintf("{TxId:%s Namespace:%s Collection:%s BlockSeq:%d SeqInBlock:%d}",
		gcommon.TextPrefix(key.TxId), gcommon.TextPrefix(key.Namespace), gcommon.TextPrefix(key.Collection), key.BlockSeq, key.SeqInBlock)
}

type Dig2CollectionConfig map[DigKey]*peer.StaticCollectionConfig

// FetchedPvtDataContainer container for pvt data elements
// returned by Fetcher
type FetchedPvtDataContainer struct {
	AvailableElements []*gossip.PvtDataElement
	PurgedElements    []*gossip.PvtDataDigest
}

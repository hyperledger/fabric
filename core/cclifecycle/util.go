/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package cclifecycle

import (
	"github.com/hyperledger/fabric/common/chaincode"
	"github.com/hyperledger/fabric/core/common/ccprovider"
	"github.com/hyperledger/fabric/core/common/privdata"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"
)

// AcceptAll returns a predicate that accepts all Metadata
var AcceptAll ChaincodePredicate = func(cc chaincode.Metadata) bool {
	return true
}

// ChaincodePredicate accepts or rejects chaincode based on its metadata
type ChaincodePredicate func(cc chaincode.Metadata) bool

// DeployedChaincodes retrieves the metadata of the given deployed chaincodes
func DeployedChaincodes(q Query, filter ChaincodePredicate, loadCollections bool, chaincodes ...string) (chaincode.MetadataSet, error) {
	defer q.Done()

	var res chaincode.MetadataSet
	for _, cc := range chaincodes {
		data, err := q.GetState("lscc", cc)
		if err != nil {
			Logger.Errorf("Failed querying lscc namespace: %.256s", err.Error())
			return nil, errors.WithStack(err)
		}
		if len(data) == 0 {
			Logger.Debugf("Chaincode %.256q isn't instantiated", cc)
			continue
		}
		ccInfo, err := extractCCInfo(data)
		if err != nil {
			Logger.Errorf("Failed extracting chaincode info about %.256q from LSCC returned payload. Error: %.256s", cc, err.Error())
			continue
		}
		if ccInfo.GetName() != cc {
			Logger.Errorf("Chaincode %.256q is listed in LSCC as %.256q", cc, ccInfo.GetName())
			continue
		}

		instCC := chaincode.Metadata{
			Name:    ccInfo.GetName(),
			Version: ccInfo.GetVersion(),
			Id:      ccInfo.GetId(),
			Policy:  ccInfo.GetPolicy(),
		}

		if !filter(instCC) {
			Logger.Debugf("Filtered out chaincode %.256q of version %.256q", instCC.Name, instCC.Version)
			continue
		}

		if loadCollections {
			key := privdata.BuildCollectionKVSKey(cc)
			collectionData, err := q.GetState("lscc", key)
			if err != nil {
				Logger.Errorf("Failed querying lscc namespace for %.256q: %.256s", key, err.Error())
				return nil, errors.WithStack(err)
			}
			ccp, err := privdata.ParseCollectionConfig(collectionData)
			if err != nil {
				Logger.Errorf("Failed to parse collection config of chaincode %.256q: %.256s", cc, err.Error())
				return nil, errors.Wrapf(err, "failed to parse collection config")
			}
			instCC.CollectionsConfig = ccp
			Logger.Debugf("Retrieved %d collection configs of chaincode %.256q", len(ccp.GetConfig()), cc)
		}

		res = append(res, instCC)
	}
	Logger.Debugf("Returning the metadata of %d chaincodes", len(res))
	return res, nil
}

func deployedCCToNameVersion(cc chaincode.Metadata) nameVersion {
	return nameVersion{
		name:    cc.Name,
		version: cc.Version,
	}
}

func extractCCInfo(data []byte) (*ccprovider.ChaincodeData, error) {
	cd := &ccprovider.ChaincodeData{}
	if err := proto.Unmarshal(data, cd); err != nil {
		return nil, errors.Wrap(err, "failed unmarshalling lscc read value into ChaincodeData")
	}
	return cd, nil
}

type nameVersion struct {
	name    string
	version string
}

func installedCCToNameVersion(cc chaincode.InstalledChaincode) nameVersion {
	return nameVersion{
		name:    cc.Name,
		version: cc.Version,
	}
}

func names(installedChaincodes []chaincode.InstalledChaincode) []string {
	var ccs []string
	for _, cc := range installedChaincodes {
		ccs = append(ccs, cc.Name)
	}
	return ccs
}

package container

import (
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"go-smilo/src/blockchain/smilobft/crypto/blst"
	"go-smilo/src/blockchain/smilobft/node"
	"io/ioutil"
	"net"
	"os"
	"path/filepath"
	"strconv"

	"github.com/docker/docker/client"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	smilocommon "go-smilo/src/blockchain/regression/src/common"
	"go-smilo/src/blockchain/regression/src/genesis"
	"go-smilo/src/blockchain/smilobft/cmd/utils"
	"go-smilo/src/blockchain/smilobft/p2p/enode"
	"go-smilo/src/blockchain/smilobft/rpc"
)

const tendermintChainID = 2017

// NewTendermintBlockchain makes validators of a Tendermint chain, whose set is
// kept by the default Autonity contract of the node. The funded accounts get a
// balance in the genesis block too.
func NewTendermintBlockchain(network *DockerNetwork, numOfValidators int, funded ...common.Address) (Blockchain, error) {
	if network == nil {
		return nil, fmt.Errorf("Docker network is required")
	}
	dockerClient, err := client.NewEnvClient()
	if err != nil {
		return nil, fmt.Errorf("failed to connect to the Docker daemon: %v", err)
	}
	bc := &blockchain{dockerNetwork: network, dockerClient: dockerClient}
	bc.generateAccounts(numOfValidators)

	// the genesis block names the validators by their address on the network
	ips, err := network.GetFreeIPAddrs(numOfValidators)
	if err != nil {
		return nil, err
	}
	keys, _, addresses := smilocommon.GenerateKeys(numOfValidators)
	// every validator has a consensus key (BLS, Autonity 0.13.0), which the genesis block names and the node
	// reads from its keys file
	bc.consensusKeys = make(map[common.Address]blst.SecretKey)
	consensusKeys := make([]blst.SecretKey, len(keys))
	for i, key := range keys {
		if consensusKeys[i], err = blst.RandKey(); err != nil {
			return nil, err
		}
		bc.consensusKeys[crypto.PubkeyToAddress(key.PublicKey)] = consensusKeys[i]
	}
	for _, account := range bc.accounts {
		funded = append(funded, account.Address)
	}
	if bc.genesisFile, err = writeTendermintGenesis(ips, keys, consensusKeys, append(addresses, funded...)); err != nil {
		return nil, err
	}

	bc.opts = []Option{
		ImageRepository(GetGoSmiloImage()),
		ImageTag(GetGoSmiloTag()),
		DockerNetworkName(network.Name()),
		DataDir("/data"),
		WebSocket(),
		WebSocketAddress("0.0.0.0"),
		WebSocketAPI("admin,eth,net,web3,miner,txpool,debug,tendermint,aut"),
		WebSocketOrigin("*"),
		RPC(),
		RPCAddress("0.0.0.0"),
		RPCAPI("admin,eth,net,web3,miner,txpool,debug,tendermint,aut"),
		RPCOrigin("*"),
		NAT("any"),
		NoDiscover(),
		Etherbase("1a9afb711302c5f83b5902843d1c007a1a137632"),
		Mine(),
		SyncMode("full"),
		Unlock(0),
		AllowInsecureUnlock(),
		Password("password.txt"),
		Logging(true),
	}
	if err := bc.setupFullnodes(ips, keys, 0, bc.opts...); err != nil {
		return nil, err
	}
	return bc, nil
}

func writeTendermintGenesis(ips []net.IP, keys []*ecdsa.PrivateKey, consensusKeys []blst.SecretKey, funded []common.Address) (string, error) {
	// The validators of the delegated proof of stake contract (Autonity 0.12.0): the node key is the
	// validator, the account of the key its treasury and its oracle account (the contract of the oracle
	// takes the oracle accounts of the validators as its voters).
	var validators []map[string]interface{}
	for i, key := range keys {
		// the enode has the endpoint of the consensus network (acn) too
		url := enode.AppendConsensusEndpoint(ips[i].String(), strconv.Itoa(node.DefaultATCPortInt),
			enode.NewV4(&key.PublicKey, ips[i], utils.ListenPortFlag.Value, utils.ListenPortFlag.Value).URLv4())
		validators = append(validators, map[string]interface{}{
			"enode": url, "treasury": crypto.PubkeyToAddress(key.PublicKey).Hex(), "bondedStake": 100,
			"oracleAddress": crypto.PubkeyToAddress(key.PublicKey).Hex(),
			"consensusKey":  hexutil.Encode(consensusKeys[i].PublicKey().Marshal()),
		})
	}
	alloc := map[string]interface{}{}
	for _, address := range funded {
		alloc[address.Hex()] = map[string]string{"balance": "0x100000000000000000000000000000000"}
	}
	data, err := json.MarshalIndent(map[string]interface{}{
		"config": map[string]interface{}{
			"chainId": tendermintChainID, "homesteadBlock": 0, "eip150Block": 0, "eip155Block": 0, "eip158Block": 0,
			"byzantiumBlock": 0, "constantinopleBlock": 0, "petersburgBlock": 0, "istanbulBlock": 0,
			"isSmilo": true, "isGas": true, "isGasRefunded": true,
			"tendermint": map[string]interface{}{},
			"autonityContract": map[string]interface{}{
				"validators": validators, "minBaseFee": 0, "blockPeriod": 1,
				"epochPeriod": 30, "unbondingPeriod": 60, "maxCommitteeSize": 21,
			},
		},
		"difficulty": "0x1",
		"gasLimit":   "0x20000000",
		"alloc":      alloc,
	}, "", "  ")
	if err != nil {
		return "", err
	}
	// Finalize removes the directory of the genesis file
	dir, err := smilocommon.GenerateRandomDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, genesis.FileName)
	return path, ioutil.WriteFile(path, data, 0600)
}

// DialRPC opens a connection for calls which the typed client does not have.
func (eth *ethereum) DialRPC() (*rpc.Client, error) {
	return rpc.Dial("ws://" + eth.Host() + ":" + eth.wsPort)
}

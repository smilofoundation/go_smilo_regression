package functional_test

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"time"

	docker "github.com/docker/docker/client"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"

	"go-smilo/src/blockchain/regression/src/container"
	"go-smilo/src/blockchain/regression/src/interop/dockernodes"
	"go-smilo/src/blockchain/smilobft/core/types"
)

// A chain with the rules of Ethereum Classic (the section pow.classic) with the forks a few blocks apart: the miners agree on the
// chain through the forks, and PUSH0 (EIP-3855, Spiral) is an invalid opcode in a block before the fork and runs after it.
var _ = Describe("SFS-CLASSIC: the rules of Ethereum Classic in the proof of work engine", func() {
	const miners = 3
	// the block of Spiral: late enough that the first transaction is sent before it however long the set up of the containers takes (the
	// miners make about a block a second: with 8 the first transaction came in at block 9 on a slow runner, SFS-CLASSIC-01 failed once in CI)
	const spiral = 60
	var (
		ctx    = context.Background()
		cli    *docker.Client
		dir    *dockernodes.Dir
		keys   []*ecdsa.PrivateKey
		nodes  []*dockernodes.Node
		all    []*dockernodes.Node
		funded *ecdsa.PrivateKey
	)
	addr := func(k *ecdsa.PrivateKey) common.Address { return crypto.PubkeyToAddress(k.PublicKey) }

	genesis := func() []byte {
		alloc := map[string]interface{}{addr(funded).Hex(): map[string]string{"balance": "0x100000000000000000000000000000000"}}
		raw, err := json.Marshal(map[string]interface{}{
			"config": map[string]interface{}{
				"chainId": dockernodes.ChainID, "homesteadBlock": 0, "eip150Block": 0, "eip155Block": 0, "eip158Block": 0,
				"byzantiumBlock": 0, "constantinopleBlock": 0, "petersburgBlock": 0, "istanbulBlock": 0, "berlinBlock": 0,
				"noSmiloPay": true,
				"pow": map[string]interface{}{"classic": map[string]interface{}{
					"eip160Block": 0, "ecip1041Block": 0, "ecip1017Block": 1, "ecip1017EraRounds": 4,
					"eip3529Block": 5, "eip3541Block": 5, "eip3651Block": spiral, "eip3855Block": spiral, "eip3860Block": spiral,
				}},
			},
			"difficulty": "0x40000", "gasLimit": "0x1c9c380", "alloc": alloc,
		})
		Expect(err).To(BeNil())
		return raw
	}
	start := func(name string, key *ecdsa.PrivateKey) *dockernodes.Node {
		node, err := dockernodes.Start(ctx, cli, dir, dockernodes.Spec{
			Name: name, Image: container.GetGoSmiloImage(), Tag: "latest", Network: dockerNetwork.Name(),
			Genesis: "classic.json", NodeKey: hex.EncodeToString(crypto.FromECDSA(key)), Mine: true,
			Args: []string{"--config", "/work/powmode.toml", "--miner.etherbase", addr(key).Hex()},
		})
		Expect(err).To(BeNil(), name)
		all = append(all, node)
		return node
	}
	// create sends a transaction of the funded account which creates a contract from the initcode, and returns the receipt when mined
	nonce := uint64(0)
	create := func(node *dockernodes.Node, initcode []byte) (status uint64, block uint64) {
		signer := types.LatestSignerForChainID(big.NewInt(dockernodes.ChainID))
		tx, err := types.SignNewTx(funded, signer, &types.LegacyTx{Nonce: nonce, GasPrice: big.NewInt(1e9), Gas: 200000, Data: initcode})
		Expect(err).To(BeNil())
		nonce++
		raw, err := tx.MarshalBinary()
		Expect(err).To(BeNil())
		var hash common.Hash
		Expect(node.RPC.Call(ctx, &hash, "eth_sendRawTransaction", hexutil.Bytes(raw))).To(BeNil())
		var receipt struct {
			Status      hexutil.Uint64 `json:"status"`
			BlockNumber hexutil.Uint64 `json:"blockNumber"`
		}
		Eventually(func() error {
			var r *struct {
				Status      hexutil.Uint64 `json:"status"`
				BlockNumber hexutil.Uint64 `json:"blockNumber"`
			}
			if err := node.RPC.Call(ctx, &r, "eth_getTransactionReceipt", hash); err != nil || r == nil {
				return fmt.Errorf("not mined yet")
			}
			receipt = *r
			return nil
		}, 3*time.Minute, time.Second).Should(BeNil())
		return uint64(receipt.Status), uint64(receipt.BlockNumber)
	}

	BeforeEach(func() {
		var err error
		cli, err = docker.NewEnvClient()
		Expect(err).To(BeNil())
		dir, err = dockernodes.NewDir()
		Expect(err).To(BeNil())
		funded, err = crypto.HexToECDSA(dockernodes.FundedKey)
		Expect(err).To(BeNil())
		keys, nodes, all, nonce = nil, nil, nil, 0
		for i := 0; i < miners; i++ {
			k, err := crypto.GenerateKey()
			Expect(err).To(BeNil())
			keys = append(keys, k)
		}
		Expect(dir.WriteFile("classic.json", genesis())).To(BeNil())
		Expect(dir.WriteFile("powmode.toml", []byte("[Eth]\nPowMode = 2\n"))).To(BeNil())
		for i, k := range keys {
			nodes = append(nodes, start(fmt.Sprintf("classic-%d", i), k))
		}
		for i, n := range nodes {
			for _, other := range nodes[i+1:] {
				Expect(n.AddPeer(ctx, other)).To(BeNil())
			}
		}
		for _, n := range nodes {
			Expect(n.WaitPeers(ctx, miners-1, 60*time.Second)).To(BeNil(), n.Name)
		}
	})

	AfterEach(func() {
		for _, n := range all {
			_ = n.Stop(ctx)
		}
		dir.Remove()
	})

	It("SFS-CLASSIC-01: PUSH0 fails before the block of Spiral and runs after it, and the miners agree on the chain", func() {
		initcode := []byte{0x5f, 0x5f, 0xf3} // PUSH0 PUSH0 RETURN
		status, block := create(nodes[0], initcode)
		Expect(block).To(BeNumerically("<", spiral), "the first transaction came in before Spiral")
		Expect(status).To(Equal(uint64(0)), "PUSH0 is not an opcode before Spiral")
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, spiral+2, 10*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
		status, block = create(nodes[1], initcode)
		Expect(block).To(BeNumerically(">=", spiral))
		Expect(status).To(Equal(uint64(1)), "PUSH0 runs from Spiral")
		var want, got struct {
			Hash string `json:"hash"`
		}
		target := hexutil.EncodeUint64(spiral)
		Expect(nodes[0].RPC.Call(ctx, &want, "eth_getBlockByNumber", target, false)).To(BeNil())
		for _, n := range nodes[1:] {
			Expect(n.RPC.Call(ctx, &got, "eth_getBlockByNumber", target, false)).To(BeNil())
			Expect(got.Hash).To(Equal(want.Hash), n.Name)
		}
	})
})

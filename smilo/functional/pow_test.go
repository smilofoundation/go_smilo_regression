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

// A chain of proof of work (the genesis key `pow`): three nodes of go-smilo mine on the CPU with the tiny dataset of the test
// mode (a nonce is searched and checked for real; there is no security in it), and a fourth which does not mine follows.
var _ = Describe("SFS-POW: the proof of work engine", func() {
	const miners = 3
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
				"byzantiumBlock": 0, "constantinopleBlock": 0, "petersburgBlock": 0,
				"noSmiloPay": true, "pow": map[string]interface{}{},
			},
			"difficulty": "0x400000", "gasLimit": "0x1c9c380", "alloc": alloc,
		})
		Expect(err).To(BeNil())
		return raw
	}
	start := func(name string, key *ecdsa.PrivateKey, mine bool) *dockernodes.Node {
		args := []string{"--config", "/work/powmode.toml"}
		if mine {
			args = append(args, "--miner.etherbase", addr(key).Hex())
		}
		node, err := dockernodes.Start(ctx, cli, dir, dockernodes.Spec{
			Name: name, Image: container.GetGoSmiloImage(), Tag: "latest", Network: dockerNetwork.Name(),
			Genesis: "pow.json", NodeKey: hex.EncodeToString(crypto.FromECDSA(key)), Mine: mine, Args: args,
		})
		Expect(err).To(BeNil(), name)
		all = append(all, node)
		return node
	}
	head := func(node *dockernodes.Node) uint64 {
		n, err := node.RPC.HeadNumber(ctx)
		Expect(err).To(BeNil())
		return n
	}

	BeforeEach(func() {
		var err error
		cli, err = docker.NewEnvClient()
		Expect(err).To(BeNil())
		dir, err = dockernodes.NewDir()
		Expect(err).To(BeNil())
		funded, err = crypto.HexToECDSA(dockernodes.FundedKey)
		Expect(err).To(BeNil())
		keys, nodes, all = nil, nil, nil
		for i := 0; i < miners; i++ {
			k, err := crypto.GenerateKey()
			Expect(err).To(BeNil())
			keys = append(keys, k)
		}
		Expect(dir.WriteFile("pow.json", genesis())).To(BeNil())
		Expect(dir.WriteFile("powmode.toml", []byte("[Eth]\nPowMode = 2\n"))).To(BeNil())
		for i, k := range keys {
			nodes = append(nodes, start(fmt.Sprintf("pow-%d", i), k, true))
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

	It("SFS-POW-01: the miners make blocks with a nonce and a difficulty, agree on the chain, and a transaction is in it", func() {
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, 6, 5*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
		check := head(nodes[0]) - 2
		var reference string
		for i, n := range nodes {
			var block struct {
				Hash       string       `json:"hash"`
				Nonce      string       `json:"nonce"`
				Difficulty *hexutil.Big `json:"difficulty"`
			}
			Expect(n.RPC.Call(ctx, &block, "eth_getBlockByNumber", hexutil.EncodeUint64(check), false)).To(BeNil())
			if i == 0 {
				reference = block.Hash
				Expect(block.Nonce).NotTo(Equal("0x0000000000000000"), "a mined block has a nonce")
				Expect(block.Difficulty.ToInt().Cmp(big.NewInt(1)) > 0).To(BeTrue(), "the difficulty is not 1")
			}
			Expect(block.Hash).To(Equal(reference), "block %d on %s", check, n.Name)
		}
		// a transaction of the funded account is in a block, on every node
		signer := types.LatestSignerForChainID(big.NewInt(dockernodes.ChainID))
		to := common.HexToAddress("0x0d3ab14bbad3d99f4203bd7a11acb94882050e7e")
		tx, err := types.SignNewTx(funded, signer, &types.LegacyTx{Nonce: 0, GasPrice: big.NewInt(1e9), Gas: 21000, To: &to, Value: big.NewInt(42)})
		Expect(err).To(BeNil())
		raw, err := tx.MarshalBinary()
		Expect(err).To(BeNil())
		var hash common.Hash
		Expect(nodes[1].RPC.Call(ctx, &hash, "eth_sendRawTransaction", hexutil.Bytes(raw))).To(BeNil())
		Eventually(func() error {
			for _, n := range nodes {
				var receipt map[string]interface{}
				if err := n.RPC.Call(ctx, &receipt, "eth_getTransactionReceipt", hash); err != nil || receipt == nil {
					return fmt.Errorf("no receipt on %s", n.Name)
				}
			}
			return nil
		}, 3*time.Minute, time.Second).Should(BeNil())
		// the protocol is eth/68: its status has the total difficulty the sync of this chain needs
		var peers []struct {
			Caps []string `json:"caps"`
		}
		Expect(nodes[0].RPC.Call(ctx, &peers, "admin_peers")).To(BeNil())
		Expect(peers).NotTo(BeEmpty())
		for _, p := range peers {
			Expect(p.Caps).To(ContainElement("eth/68"))
			Expect(p.Caps).NotTo(ContainElement("eth/69"))
		}
	})

	It("SFS-POW-02: a node which does not mine syncs the chain and follows it", func() {
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, 8, 5*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
		stranger, err := crypto.GenerateKey()
		Expect(err).To(BeNil())
		follower := start("pow-follower", stranger, false)
		Expect(follower.AddPeer(ctx, nodes[0])).To(BeNil())
		Expect(follower.WaitPeers(ctx, 1, 60*time.Second)).To(BeNil())
		target := head(nodes[0]) - 2
		_, err = follower.RPC.WaitHead(ctx, target, 5*time.Minute)
		Expect(err).To(BeNil(), "the follower syncs the chain of the miners")
		var want, got struct {
			Hash string `json:"hash"`
		}
		Expect(nodes[0].RPC.Call(ctx, &want, "eth_getBlockByNumber", hexutil.EncodeUint64(target), false)).To(BeNil())
		Expect(follower.RPC.Call(ctx, &got, "eth_getBlockByNumber", hexutil.EncodeUint64(target), false)).To(BeNil())
		Expect(got.Hash).To(Equal(want.Hash))
		_, err = follower.RPC.WaitHead(ctx, target+3, 5*time.Minute)
		Expect(err).To(BeNil())
	})
})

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

// A Raft cluster of four go-smilo members in docker (the image of this tree), and a fifth node which is not a member.
var _ = Describe("SFS-RAFT: the Raft consensus engine", func() {
	const validators = 4
	var (
		ctx    = context.Background()
		cli    *docker.Client
		dir    *dockernodes.Dir
		keys   []*ecdsa.PrivateKey
		nodes  []*dockernodes.Node // the validators
		all    []*dockernodes.Node // every node started, for the cleanup
		funded *ecdsa.PrivateKey
	)
	addr := func(k *ecdsa.PrivateKey) common.Address { return crypto.PubkeyToAddress(k.PublicKey) }

	genesis := func() []byte {
		var vals []common.Address
		alloc := map[string]interface{}{}
		for _, k := range keys {
			vals = append(vals, addr(k))
		}
		alloc[addr(funded).Hex()] = map[string]string{"balance": "0x100000000000000000000000000000000"}
		raw, err := json.Marshal(map[string]interface{}{
			"config": map[string]interface{}{
				"chainId": dockernodes.ChainID, "homesteadBlock": 0, "eip150Block": 0, "eip155Block": 0, "eip158Block": 0,
				"byzantiumBlock": 0, "constantinopleBlock": 0, "petersburgBlock": 0,
				"isSmilo": true, "isGas": true, "isGasRefunded": true,
				"raft": map[string]interface{}{"members": vals, "block-period": 1, "tick-ms": 100, "election-ticks": 10},
			},
			"extraData":  hexutil.Encode(make([]byte, types.RaftExtraVanity+types.RaftExtraSeal)),
			"mixHash":    types.RaftDigest.Hex(),
			"difficulty": "0x1",
			"gasLimit":   "0x20000000",
			"alloc":      alloc,
		})
		Expect(err).To(BeNil())
		return raw
	}
	start := func(name string, key *ecdsa.PrivateKey, mine bool) *dockernodes.Node {
		node, err := dockernodes.Start(ctx, cli, dir, dockernodes.Spec{
			Name: name, Image: container.GetGoSmiloImage(), Tag: "latest", Network: dockerNetwork.Name(),
			Genesis: "raft.json", NodeKey: hex.EncodeToString(crypto.FromECDSA(key)), Mine: mine, APIs: "raft",
		})
		Expect(err).To(BeNil(), name)
		all = append(all, node)
		return node
	}
	header := func(node *dockernodes.Node, number uint64) (*types.Header, common.Hash) {
		var raw json.RawMessage
		Expect(node.RPC.Call(ctx, &raw, "eth_getBlockByNumber", hexutil.EncodeUint64(number), false)).To(BeNil())
		Expect(string(raw)).NotTo(Equal("null"), "%s has no block %d", node.Name, number)
		var h types.Header
		Expect(json.Unmarshal(raw, &h)).To(BeNil())
		var named struct{ Hash common.Hash }
		Expect(json.Unmarshal(raw, &named)).To(BeNil())
		return &h, named.Hash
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
		for i := 0; i < validators; i++ {
			k, err := crypto.GenerateKey()
			Expect(err).To(BeNil())
			keys = append(keys, k)
		}
		Expect(dir.WriteFile("raft.json", genesis())).To(BeNil())
		for i, k := range keys {
			nodes = append(nodes, start(fmt.Sprintf("raft-%d", i), k, true))
		}
		for i, n := range nodes {
			for _, other := range nodes[i+1:] {
				Expect(n.AddPeer(ctx, other)).To(BeNil())
			}
		}
		for _, n := range nodes {
			Expect(n.WaitPeers(ctx, validators-1, 60*time.Second)).To(BeNil(), n.Name)
		}
	})

	AfterEach(func() {
		for _, n := range all {
			_ = n.Stop(ctx)
		}
		dir.Remove()
	})

	It("SFS-RAFT-01: the members make blocks, each signed by a member, and a transaction is in them", func() {
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, 5, 3*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
		validatorSet := map[common.Address]bool{}
		for _, k := range keys {
			validatorSet[addr(k)] = true
		}
		for number := uint64(1); number <= 5; number++ {
			h0, hash0 := header(nodes[0], number)
			Expect(h0.Hash()).To(Equal(hash0), "block %d: the hash of the block has its signature in it", number)
			Expect(h0.MixDigest).To(Equal(types.RaftDigest))
			signer, err := types.RaftSigner(h0)
			Expect(err).To(BeNil())
			Expect(validatorSet[signer]).To(BeTrue(), "block %d is signed by a member", number)
			Expect(h0.Coinbase).To(Equal(signer), "block %d: the coinbase is the signer", number)
			for _, n := range nodes[1:] {
				_, hash := header(n, number)
				Expect(hash).To(Equal(hash0), "block %d on %s", number, n.Name)
			}
		}

		// a transaction of the funded account is in a block, on every node
		signer := types.LatestSignerForChainID(big.NewInt(dockernodes.ChainID))
		to := common.HexToAddress("0x0d3ab14bbad3d99f4203bd7a11acb94882050e7e")
		tx, err := types.SignNewTx(funded, signer, &types.LegacyTx{Nonce: 0, GasPrice: big.NewInt(1e9), Gas: 21000, To: &to, Value: big.NewInt(42)})
		Expect(err).To(BeNil())
		raw, err := tx.MarshalBinary()
		Expect(err).To(BeNil())
		var hash common.Hash
		Expect(nodes[2].RPC.Call(ctx, &hash, "eth_sendRawTransaction", hexutil.Bytes(raw))).To(BeNil())
		Eventually(func() error {
			for _, n := range nodes {
				var receipt map[string]interface{}
				if err := n.RPC.Call(ctx, &receipt, "eth_getTransactionReceipt", hash); err != nil || receipt == nil {
					return fmt.Errorf("no receipt on %s", n.Name)
				}
			}
			return nil
		}, 2*time.Minute, time.Second).Should(BeNil())

		// the RPC of the engine: one leader and the warning
		leaders := 0
		for _, n := range nodes {
			var role string
			Expect(n.RPC.Call(ctx, &role, "raft_role")).To(BeNil())
			if role == "leader" {
				leaders++
			}
			var cluster struct {
				Warning string
				Members []common.Address
			}
			Expect(n.RPC.Call(ctx, &cluster, "raft_cluster")).To(BeNil())
			Expect(cluster.Warning).To(ContainSubstring("NOT Byzantine fault tolerant"))
			Expect(cluster.Members).To(HaveLen(validators))
		}
		Expect(leaders).To(Equal(1))
	})

	It("SFS-RAFT-02: with the leader down another one is elected and the chain goes on, with two down it stops", func() {
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, 3, 3*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
		// the leader is the one to stop: the others have to elect one
		leader := 0
		for i, n := range nodes {
			var role string
			Expect(n.RPC.Call(ctx, &role, "raft_role")).To(BeNil())
			if role == "leader" {
				leader = i
			}
		}
		Expect(nodes[leader].Stop(ctx)).To(BeNil())
		var alive []*dockernodes.Node
		for i, n := range nodes {
			if i != leader {
				alive = append(alive, n)
			}
		}
		start := head(alive[0])
		for _, n := range alive {
			_, err := n.RPC.WaitHead(ctx, start+4, 3*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}

		Expect(alive[0].Stop(ctx)).To(BeNil())
		alive = alive[1:]
		time.Sleep(5 * time.Second) // what was in flight
		frozen := head(alive[0])
		time.Sleep(25 * time.Second)
		for _, n := range alive {
			Expect(head(n)).To(BeNumerically("<=", frozen+1), "%s made blocks without a quorum", n.Name)
		}
	})

	It("SFS-RAFT-03: a node which is not a member syncs the chain and follows it", func() {
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, 8, 3*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
		stranger, err := crypto.GenerateKey()
		Expect(err).To(BeNil())
		follower := start("raft-follower", stranger, false)
		Expect(follower.AddPeer(ctx, nodes[0])).To(BeNil())
		Expect(follower.WaitPeers(ctx, 1, 60*time.Second)).To(BeNil())

		target := head(nodes[0])
		_, err = follower.RPC.WaitHead(ctx, target, 3*time.Minute)
		Expect(err).To(BeNil(), "the follower syncs the chain of the members")
		_, want := header(nodes[0], target)
		_, got := header(follower, target)
		Expect(got).To(Equal(want))
		// and it follows what comes after
		_, err = follower.RPC.WaitHead(ctx, target+3, 3*time.Minute)
		Expect(err).To(BeNil())
	})
})

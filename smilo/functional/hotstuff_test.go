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
	hsCore "go-smilo/src/blockchain/smilobft/consensus/hotstuff/core"
	"go-smilo/src/blockchain/smilobft/core/types"
)

// A HotStuff network of four go-smilo validators in docker (the image of this tree), and a fifth node which is not a validator.
var _ = Describe("SFS-HOTSTUFF: the HotStuff consensus engine", func() {
	const validators = 4
	var (
		ctx    = context.Background()
		cli    *docker.Client
		dir    *dockernodes.Dir
		keys   []*ecdsa.PrivateKey
		nodes  []*dockernodes.Node // the validators
		all    []*dockernodes.Node // every node started, for the cleanup
		funded *ecdsa.PrivateKey
		line   bool // the validators are connected in a line, not each with each
		voting bool // the validators can vote others in and out
	)
	addr := func(k *ecdsa.PrivateKey) common.Address { return crypto.PubkeyToAddress(k.PublicKey) }

	genesis := func() []byte {
		var vals []common.Address
		alloc := map[string]interface{}{}
		for _, k := range keys {
			vals = append(vals, addr(k))
		}
		alloc[addr(funded).Hex()] = map[string]string{"balance": "0x100000000000000000000000000000000"}
		h := &types.Header{}
		Expect(types.SetQBFTExtra(h, &types.QBFTExtra{Validators: vals, CommittedSeal: [][]byte{}})).To(BeNil())
		engine := map[string]interface{}{"epoch": 30000, "policy": 0, "block-period": 1, "request-timeout": 2000}
		if voting {
			engine["validator-vote-block"] = 1
		}
		raw, err := json.Marshal(map[string]interface{}{
			"config": map[string]interface{}{
				"chainId": dockernodes.ChainID, "homesteadBlock": 0, "eip150Block": 0, "eip155Block": 0, "eip158Block": 0,
				"byzantiumBlock": 0, "constantinopleBlock": 0, "petersburgBlock": 0,
				"isSmilo": true, "isGas": true, "isGasRefunded": true,
				"hotstuff": engine,
			},
			"extraData":  hexutil.Encode(h.Extra),
			"mixHash":    types.HotStuffDigest.Hex(),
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
			Genesis: "hotstuff.json", NodeKey: hex.EncodeToString(crypto.FromECDSA(key)), Mine: mine, APIs: "hotstuff",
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
		line, voting = false, false
	})

	// the network starts after the BeforeEach blocks of a context have set it up
	JustBeforeEach(func() {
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
		Expect(dir.WriteFile("hotstuff.json", genesis())).To(BeNil())
		for i, k := range keys {
			nodes = append(nodes, start(fmt.Sprintf("hotstuff-%d", i), k, true))
		}
		for i, n := range nodes {
			for j, other := range nodes[i+1:] {
				if line && j > 0 {
					break
				}
				Expect(n.AddPeer(ctx, other)).To(BeNil())
			}
		}
		for i, n := range nodes {
			peers := validators - 1
			if line {
				if peers = 2; i == 0 || i == validators-1 {
					peers = 1
				}
			}
			Expect(n.WaitPeers(ctx, peers, 60*time.Second)).To(BeNil(), n.Name)
		}
	})

	AfterEach(func() {
		if CurrentGinkgoTestDescription().Failed {
			for _, n := range all {
				fmt.Printf("---- log of %s\n%s\n", n.Name, n.Logs(ctx))
			}
		}
		for _, n := range all {
			_ = n.Stop(ctx)
		}
		dir.Remove()
	})

	It("SFS-HOTSTUFF-01: the validators make blocks, each with the committed seals of a quorum, and a transaction is in them", func() {
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, 5, 3*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
		validatorSet := map[common.Address]bool{}
		for _, k := range keys {
			validatorSet[addr(k)] = true
		}
		quorum := hsCore.QuorumSize(validators)
		for number := uint64(1); number <= 5; number++ {
			h0, hash0 := header(nodes[0], number)
			Expect(h0.Hash()).To(Equal(hash0), "block %d: the hash is the one of the header without seals and round", number)
			Expect(h0.MixDigest).To(Equal(types.HotStuffDigest))
			Expect(validatorSet[h0.Coinbase]).To(BeTrue(), "block %d is proposed by a validator", number)
			signers, err := types.QBFTAddressesOfSeals(h0)
			Expect(err).To(BeNil())
			Expect(len(signers)).To(BeNumerically(">=", quorum), "block %d", number)
			seen := map[common.Address]bool{}
			for _, s := range signers {
				Expect(validatorSet[s]).To(BeTrue(), "a seal of a stranger on block %d", number)
				Expect(seen[s]).To(BeFalse(), "a seal twice on block %d", number)
				seen[s] = true
			}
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

		var vals []common.Address
		Expect(nodes[0].RPC.Call(ctx, &vals, "hotstuff_getValidators", "latest")).To(BeNil())
		Expect(vals).To(HaveLen(validators))
	})

	It("SFS-HOTSTUFF-02: with one validator down the chain goes on, with two down it stops", func() {
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, 3, 3*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
		Expect(nodes[0].Stop(ctx)).To(BeNil())
		alive := nodes[1:]
		start := head(alive[0])
		// a round change may be needed when the proposer is the one which is gone
		for _, n := range alive {
			_, err := n.RPC.WaitHead(ctx, start+4, 3*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}

		Expect(nodes[1].Stop(ctx)).To(BeNil())
		alive = nodes[2:]
		time.Sleep(5 * time.Second) // what was in flight
		frozen := head(alive[0])
		time.Sleep(25 * time.Second)
		for _, n := range alive {
			Expect(head(n)).To(BeNumerically("<=", frozen+1), "%s made blocks without a quorum", n.Name)
		}
	})

	It("SFS-HOTSTUFF-03: a node which is not a validator syncs the chain and follows it", func() {
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, 8, 3*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
		stranger, err := crypto.GenerateKey()
		Expect(err).To(BeNil())
		follower := start("hotstuff-follower", stranger, false)
		Expect(follower.AddPeer(ctx, nodes[0])).To(BeNil())
		Expect(follower.WaitPeers(ctx, 1, 60*time.Second)).To(BeNil())

		target := head(nodes[0])
		_, err = follower.RPC.WaitHead(ctx, target, 3*time.Minute)
		Expect(err).To(BeNil(), "the follower syncs the chain of the validators")
		_, want := header(nodes[0], target)
		_, got := header(follower, target)
		Expect(got).To(Equal(want))
		// and it follows what comes after
		_, err = follower.RPC.WaitHead(ctx, target+3, 3*time.Minute)
		Expect(err).To(BeNil())
	})

	Context("with the validators connected in a line", func() {
		BeforeEach(func() { line = true })

		It("SFS-HOTSTUFF-04: every height is decided in view zero, whoever leads it: the messages are passed on", func() {
			for _, n := range nodes {
				_, err := n.RPC.WaitHead(ctx, 3, 3*time.Minute)
				Expect(err).To(BeNil(), n.Name)
			}
			// the first blocks are made while the validators connect: the check starts after them
			first := head(nodes[0]) + 1
			last := first + 15
			for _, n := range nodes {
				_, err := n.RPC.WaitHead(ctx, last, 3*time.Minute)
				Expect(err).To(BeNil(), n.Name)
			}
			proposers := map[common.Address]bool{}
			for number := first; number <= last; number++ {
				h, hash := header(nodes[0], number)
				extra, err := types.ExtractQBFTExtra(h)
				Expect(err).To(BeNil())
				Expect(extra.Round).To(BeZero(), "block %d needed another view", number)
				proposers[h.Coinbase] = true
				for _, n := range nodes[1:] {
					_, other := header(n, number)
					Expect(other).To(Equal(hash), "block %d on %s", number, n.Name)
				}
			}
			Expect(proposers).To(HaveLen(validators), "not every validator led a height")
		})
	})

	Context("with votes on the validator set", func() {
		BeforeEach(func() { voting = true })

		It("SFS-HOTSTUFF-05: the validators vote a fifth in, which then makes blocks, and out again", func() {
			for _, n := range nodes {
				_, err := n.RPC.WaitHead(ctx, 3, 3*time.Minute)
				Expect(err).To(BeNil(), n.Name)
			}
			key, err := crypto.GenerateKey()
			Expect(err).To(BeNil())
			fifth := start("hotstuff-fifth", key, true)
			for _, n := range nodes {
				Expect(fifth.AddPeer(ctx, n)).To(BeNil())
			}
			Expect(fifth.WaitPeers(ctx, validators, 60*time.Second)).To(BeNil())

			validatorCount := func() int {
				var vals []common.Address
				Expect(nodes[0].RPC.Call(ctx, &vals, "hotstuff_getValidators", "latest")).To(BeNil())
				return len(vals)
			}
			propose := func(voters []*dockernodes.Node, add bool) {
				for _, n := range voters {
					Expect(n.RPC.Call(ctx, nil, "hotstuff_discard", addr(key))).To(BeNil())
					Expect(n.RPC.Call(ctx, nil, "hotstuff_propose", addr(key), add)).To(BeNil())
				}
			}
			after := func(more uint64, on []*dockernodes.Node) {
				target := head(on[0]) + more
				for _, n := range on {
					_, err := n.RPC.WaitHead(ctx, target, 3*time.Minute)
					Expect(err).To(BeNil(), n.Name)
				}
			}

			propose(nodes[:2], true)
			after(6, nodes)
			Expect(validatorCount()).To(Equal(validators), "two of four validators added a fifth")
			propose(nodes[2:3], true)
			Eventually(validatorCount, 90*time.Second, time.Second).Should(Equal(validators + 1))

			next := head(nodes[0])
			Eventually(func() bool {
				for top := head(nodes[0]); next <= top; next++ {
					if h, _ := header(nodes[0], next); h.Coinbase == addr(key) {
						return true
					}
				}
				return false
			}, 90*time.Second, time.Second).Should(BeTrue(), "no block of the fifth validator")

			// four of five: with one of the first stopped the new validator is needed
			Expect(nodes[1].Stop(ctx)).To(BeNil())
			alive := []*dockernodes.Node{nodes[0], nodes[2], nodes[3], fifth}
			after(5, alive)

			propose(alive[:3], false)
			Eventually(validatorCount, 90*time.Second, time.Second).Should(Equal(validators))
			removed := head(nodes[0])
			after(9, alive)
			// the last block is fixed once: the node which was voted out is no validator, it follows by the announcements and is a block
			// behind the head of the others at any moment, so the head of the others must not be read again for each block
			last := head(nodes[0])
			_, err = fifth.RPC.WaitHead(ctx, last, 3*time.Minute)
			Expect(err).To(BeNil(), "the node which was voted out follows the chain")
			for number := removed + 2; number <= last; number++ {
				h, hash := header(nodes[0], number)
				Expect(h.Coinbase).NotTo(Equal(addr(key)), "block %d of a validator which was voted out", number)
				signers, err := types.QBFTAddressesOfSeals(h)
				Expect(err).To(BeNil())
				Expect(signers).NotTo(ContainElement(addr(key)), "block %d", number)
				_, got := header(fifth, number)
				Expect(got).To(Equal(hash), "the node which was voted out follows the chain")
			}
		})
	})
})

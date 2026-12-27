package functional_test

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"fmt"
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

// The validators of the chained engines, of Fast-HotStuff and of MonadBFT change by votes (go-smilo #218, round 2; #212, round B; #221, round B): a network of five nodes of which four are the validators of
// the genesis, which has validator-vote-block 1 and an epoch of 8 blocks. Three of the four vote the fifth in, it becomes a validator at the
// checkpoint after, and then the chain needs it: with one of the first stopped, a quorum is four of the five. It is voted out again.
var _ = Describe("SFS-CHAINED-VOTES: validator votes on the chained engines and Fast-HotStuff", func() {
	// stopped is the validator which is stopped when the fifth is needed. In MonadBFT the validator after the stopped one makes no block (it takes
	// up the block of the one before), so the stopped one is the one before the fifth: the three voters which are left have blocks to put their votes in.
	for _, engine := range []struct {
		name, digest string
		stopped      int
	}{
		{"chainedhotstuff", types.ChainedHotStuffDigest.Hex(), 0},
		{"jolteon", types.JolteonDigest.Hex(), 0},
		{"fasthotstuff", types.FastHotStuffDigest.Hex(), 0},
		{"monadbft", types.MonadDigest.Hex(), 3},
	} {
		engine := engine
		Describe(engine.name, func() {
			const validators = 4
			var (
				ctx    = context.Background()
				cli    *docker.Client
				dir    *dockernodes.Dir
				keys   []*ecdsa.PrivateKey
				addrs  []common.Address // of the five: the first four are the validators of the genesis
				nodes  []*dockernodes.Node
				funded *ecdsa.PrivateKey
			)

			genesis := func() []byte {
				alloc := map[string]interface{}{}
				alloc[crypto.PubkeyToAddress(funded.PublicKey).Hex()] = map[string]string{"balance": "0x100000000000000000000000000000000"}
				raw, err := json.Marshal(map[string]interface{}{
					"config": map[string]interface{}{
						"chainId": dockernodes.ChainID, "homesteadBlock": 0, "eip150Block": 0, "eip155Block": 0, "eip158Block": 0,
						"byzantiumBlock": 0, "constantinopleBlock": 0, "petersburgBlock": 0,
						"isSmilo": true, "isGas": true, "isGasRefunded": true,
						engine.name: map[string]interface{}{"validators": addrs[:validators], "block-period": 1, "round-timeout": 1500,
							"validator-vote-block": 1, "epoch": 8},
					},
					"extraData":  hexutil.Encode(make([]byte, types.BFTExtraVanity)),
					"mixHash":    engine.digest,
					"difficulty": "0x1",
					"gasLimit":   "0x20000000",
					"alloc":      alloc,
				})
				Expect(err).To(BeNil())
				return raw
			}
			header := func(node *dockernodes.Node, number uint64) *types.Header {
				var raw json.RawMessage
				Expect(node.RPC.Call(ctx, &raw, "eth_getBlockByNumber", hexutil.EncodeUint64(number), false)).To(BeNil())
				Expect(string(raw)).NotTo(Equal("null"), "%s has no block %d", node.Name, number)
				var h types.Header
				Expect(json.Unmarshal(raw, &h)).To(BeNil())
				return &h
			}
			head := func(node *dockernodes.Node) uint64 {
				n, err := node.RPC.HeadNumber(ctx)
				Expect(err).To(BeNil())
				return n
			}
			validatorsOf := func(node *dockernodes.Node) []common.Address {
				var out []common.Address
				Expect(node.RPC.Call(ctx, &out, engine.name+"_getValidators", "latest")).To(BeNil())
				return out
			}
			propose := func(voters []*dockernodes.Node, add bool) {
				for _, n := range voters {
					Expect(n.RPC.Call(ctx, nil, engine.name+"_discard", addrs[validators])).To(BeNil(), n.Name)
					Expect(n.RPC.Call(ctx, nil, engine.name+"_propose", addrs[validators], add)).To(BeNil(), n.Name)
				}
			}

			BeforeEach(func() {
				var err error
				cli, err = docker.NewEnvClient()
				Expect(err).To(BeNil())
				dir, err = dockernodes.NewDir()
				Expect(err).To(BeNil())
				funded, err = crypto.HexToECDSA(dockernodes.FundedKey)
				Expect(err).To(BeNil())
				keys, addrs, nodes = nil, nil, nil
				for i := 0; i < validators+1; i++ {
					k, err := crypto.GenerateKey()
					Expect(err).To(BeNil())
					keys, addrs = append(keys, k), append(addrs, crypto.PubkeyToAddress(k.PublicKey))
				}
				Expect(dir.WriteFile(engine.name+"-votes.json", genesis())).To(BeNil())
				for i, k := range keys {
					node, err := dockernodes.Start(ctx, cli, dir, dockernodes.Spec{
						Name: fmt.Sprintf("%s-votes-%d", engine.name, i), Image: container.GetGoSmiloImage(), Tag: container.GetGoSmiloTag(), Network: dockerNetwork.Name(),
						Genesis: engine.name + "-votes.json", NodeKey: hex.EncodeToString(crypto.FromECDSA(k)), Mine: true, APIs: engine.name,
					})
					Expect(err).To(BeNil())
					nodes = append(nodes, node)
				}
				for i, n := range nodes {
					for _, other := range nodes[i+1:] {
						Expect(n.AddPeer(ctx, other)).To(BeNil())
					}
				}
				for _, n := range nodes {
					Expect(n.WaitPeers(ctx, validators, 60*time.Second)).To(BeNil(), n.Name)
				}
			})

			AfterEach(func() {
				if CurrentGinkgoTestDescription().Failed {
					for _, n := range nodes {
						fmt.Printf("---- log of %s\n%s\n", n.Name, n.Logs(ctx))
					}
				}
				for _, n := range nodes {
					_ = n.Stop(ctx)
				}
				dir.Remove()
			})

			It("SFS-CHAINED-VOTES-01: a validator is voted in, the chain needs it, and it is voted out again", func() {
				first, fifth := nodes[:validators], nodes[validators]
				for _, n := range nodes {
					_, err := n.RPC.WaitHead(ctx, 3, 3*time.Minute)
					Expect(err).To(BeNil(), n.Name)
				}
				Expect(validatorsOf(first[0])).To(HaveLen(validators))

				// two of four are not more than half
				propose(first[:2], true)
				_, err := first[0].RPC.WaitHead(ctx, head(first[0])+12, 3*time.Minute)
				Expect(err).To(BeNil())
				Expect(validatorsOf(first[0])).To(HaveLen(validators), "two of four validators added a fifth")

				// three of four are
				propose(first[2:3], true)
				Eventually(func() int { return len(validatorsOf(first[0])) }, 3*time.Minute, time.Second).Should(Equal(validators + 1))
				for _, n := range nodes {
					Eventually(func() []common.Address { return validatorsOf(n) }, time.Minute, time.Second).Should(Equal(validatorsOf(first[0])), n.Name)
				}

				// a header carries the vote, a checkpoint header the list, and the fifth proposes
				top := head(first[0])
				var voted, checkpoints int
				for number := uint64(1); number <= top; number++ {
					h := header(first[0], number)
					var vote *types.ValidatorVote
					var checkpoint *types.JolteonCheckpoint
					if engine.name == "monadbft" {
						extra, err := types.ExtractMonadExtra(h)
						Expect(err).To(BeNil())
						vote, checkpoint = extra.Vote, extra.Checkpoint
					} else {
						extra, err := types.ExtractJolteonExtra(h)
						Expect(err).To(BeNil())
						vote, checkpoint = extra.Vote, extra.Checkpoint
					}
					if vote != nil && vote.RecipientAddress == addrs[validators] {
						voted++
					}
					if checkpoint != nil {
						checkpoints++
						Expect(number%8).To(BeZero(), "a checkpoint at the epoch")
					}
				}
				Expect(voted).To(BeNumerically(">=", 3), "the votes are in the headers")
				Expect(checkpoints).To(BeNumerically(">", 0))
				Eventually(func() bool {
					t := head(first[0])
					for number := t; number > t-10 && number > 0; number-- {
						if header(first[0], number).Coinbase == addrs[validators] {
							return true
						}
					}
					return false
				}, 3*time.Minute, time.Second).Should(BeTrue(), "the new validator proposes blocks")

				// with one of the first down, a quorum of five is four: the chain needs the fifth
				stopped := first[engine.stopped]
				Expect(stopped.Stop(ctx)).To(BeNil())
				var running []*dockernodes.Node
				for _, n := range first {
					if n != stopped {
						running = append(running, n)
					}
				}
				alive := append(append([]*dockernodes.Node{}, running...), fifth)
				from := head(alive[0])
				for _, n := range alive {
					_, err := n.RPC.WaitHead(ctx, from+10, 3*time.Minute)
					Expect(err).To(BeNil(), n.Name)
				}

				// vote it out: the three left of the first
				propose(running, false)
				Eventually(func() int { return len(validatorsOf(running[0])) }, 3*time.Minute, time.Second).Should(Equal(validators))
				Expect(validatorsOf(running[0])).NotTo(ContainElement(addrs[validators]))
				to := head(running[0])
				for _, n := range running {
					_, err := n.RPC.WaitHead(ctx, to+10, 3*time.Minute)
					Expect(err).To(BeNil(), "the chain goes on with three of four: "+n.Name)
				}
			})
		})
	}
})

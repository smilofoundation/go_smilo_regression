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
	"go-smilo/src/blockchain/smilobft/consensus/hotstuff/blscert"
	"go-smilo/src/blockchain/smilobft/consensus/monadcert"
	"go-smilo/src/blockchain/smilobft/core/types"
	"go-smilo/src/blockchain/smilobft/crypto/blst"
	"go-smilo/src/blockchain/smilobft/params"
)

// A network of four validators of MonadBFT, with the BLS keys of the validators in the genesis (go-smilo #221): the QC of every block
// is one aggregate and a bitmap; the TC of a failed view is a list of groups (it is in the proposals and the timeouts, not in the blocks,
// so the spec sees the views which went by).
var _ = Describe("SFS-MONADBFT-BLS: MonadBFT with BLS aggregate certificates", func() {
	for _, engine := range []struct {
		name, digest string
		leader       func([]common.Address, uint64) common.Address
	}{
		{"monadbft", types.MonadDigest.Hex(), func(v []common.Address, r uint64) common.Address { return v[r%uint64(len(v))] }},
	} {
		engine := engine
		Describe(engine.name, func() {
			const validators = 4
			var (
				ctx    = context.Background()
				cli    *docker.Client
				dir    *dockernodes.Dir
				keys   []*ecdsa.PrivateKey
				secret []blst.SecretKey
				bls    = map[common.Address]params.BLSKey{}
				addrs  []common.Address
				nodes  []*dockernodes.Node
				funded *ecdsa.PrivateKey
			)

			genesis := func() []byte {
				alloc := map[string]interface{}{}
				entries := map[string]params.BLSKey{}
				for a, k := range bls {
					entries[a.Hex()] = k
				}
				alloc[crypto.PubkeyToAddress(funded.PublicKey).Hex()] = map[string]string{"balance": "0x100000000000000000000000000000000"}
				raw, err := json.Marshal(map[string]interface{}{
					"config": map[string]interface{}{
						"chainId": dockernodes.ChainID, "homesteadBlock": 0, "eip150Block": 0, "eip155Block": 0, "eip158Block": 0,
						"byzantiumBlock": 0, "constantinopleBlock": 0, "petersburgBlock": 0,
						"isSmilo": true, "isGas": true, "isGasRefunded": true,
						engine.name: map[string]interface{}{"validators": addrs, "block-period": 1, "round-timeout": 1500, "bls-keys": entries},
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
			certs := func() types.MonadChain {
				// the last node: the specs stop the first ones
				_, genesisHash := header(nodes[len(nodes)-1], 0)
				c, err := monadcert.New(addrs, genesisHash, big.NewInt(dockernodes.ChainID), bls, common.Address{}, nil)
				Expect(err).To(BeNil())
				Expect(c.BLS()).To(BeTrue())
				return types.MonadChain{Validators: addrs, Genesis: genesisHash, Certs: c}
			}

			BeforeEach(func() {
				var err error
				cli, err = docker.NewEnvClient()
				Expect(err).To(BeNil())
				dir, err = dockernodes.NewDir()
				Expect(err).To(BeNil())
				funded, err = crypto.HexToECDSA(dockernodes.FundedKey)
				Expect(err).To(BeNil())
				keys, secret, addrs, nodes = nil, nil, nil, nil
				bls = map[common.Address]params.BLSKey{}
				for i := 0; i < validators; i++ {
					k, err := crypto.GenerateKey()
					Expect(err).To(BeNil())
					s, err := blst.RandKey()
					Expect(err).To(BeNil())
					a := crypto.PubkeyToAddress(k.PublicKey)
					key, proof := blscert.Prove(big.NewInt(dockernodes.ChainID), a, s)
					bls[a] = params.BLSKey{Key: key, Proof: proof}
					keys, secret, addrs = append(keys, k), append(secret, s), append(addrs, a)
				}
				Expect(dir.WriteFile(engine.name+"-bls.json", genesis())).To(BeNil())
				for i, k := range keys {
					node, err := dockernodes.Start(ctx, cli, dir, dockernodes.Spec{
						Name: fmt.Sprintf("%s-bls-%d", engine.name, i), Image: container.GetGoSmiloImage(), Tag: "latest", Network: dockerNetwork.Name(),
						Genesis: engine.name + "-bls.json", NodeKey: hex.EncodeToString(crypto.FromECDSA(k)), BLSKey: secret[i], Mine: true, APIs: engine.name,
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
					Expect(n.WaitPeers(ctx, validators-1, 60*time.Second)).To(BeNil(), n.Name)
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

			It("SFS-MONADBFT-BLS-01: the blocks carry one aggregate and a bitmap as the QC, a transaction is in them, and the RPC shows the key of the genesis", func() {
				for _, n := range nodes {
					_, err := n.RPC.WaitHead(ctx, 6, 3*time.Minute)
					Expect(err).To(BeNil(), n.Name)
				}
				c := certs()
				for number := uint64(1); number <= 6; number++ {
					h0, hash0 := header(nodes[0], number)
					extra, err := types.CanonicalMonadExtra(h0)
					Expect(err).To(BeNil())
					Expect(h0.Coinbase).To(Equal(engine.leader(addrs, extra.BlockView)), "block %d is proposed by the leader of view %d", number, extra.BlockView)
					Expect(extra.QC.BlockHash).To(Equal(h0.ParentHash))
					if extra.QC.View > 0 {
						Expect(extra.QC.Sigs).To(BeEmpty(), "block %d has no list of signatures", number)
						Expect(extra.QC.Agg).To(HaveLen(96))
						Expect(c.VerifyQC(extra.QC)).To(BeNil(), "the QC of the parent of block %d", number)
					}
					for _, n := range nodes[1:] {
						_, hash := header(n, number)
						Expect(hash).To(Equal(hash0), "block %d on %s", number, n.Name)
					}
				}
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

				for i, n := range nodes {
					var key struct {
						Address common.Address
						Key     hexutil.Bytes
						Proof   hexutil.Bytes
					}
					Expect(n.RPC.Call(ctx, &key, engine.name+"_blsKey")).To(BeNil())
					Expect(key.Address).To(Equal(addrs[i]))
					Expect(key.Key).To(Equal(bls[addrs[i]].Key))
					Expect(key.Proof).To(Equal(bls[addrs[i]].Proof))
				}
			})

			It("SFS-MONADBFT-BLS-02: with one validator down the views it leads go by on TCs of groups and the chain goes on, with two down it stops", func() {
				for _, n := range nodes {
					_, err := n.RPC.WaitHead(ctx, 3, 3*time.Minute)
					Expect(err).To(BeNil(), n.Name)
				}
				Expect(nodes[0].Stop(ctx)).To(BeNil())
				alive := nodes[1:]
				from := head(alive[0])
				for _, n := range alive {
					_, err := n.RPC.WaitHead(ctx, from+10, 3*time.Minute)
					Expect(err).To(BeNil(), n.Name)
				}
				c := certs()
				// a failed view leaves no block: the views of two blocks in a row are not consecutive (the QC in the header is of the
				// parent's own view or of the view in which the parent was proposed again)
				skipped := 0
				prev, _ := header(alive[0], from)
				prevExtra, err := types.CanonicalMonadExtra(prev)
				Expect(err).To(BeNil())
				for number := from + 1; number <= from+10; number++ {
					h, _ := header(alive[0], number)
					extra, err := types.CanonicalMonadExtra(h)
					Expect(err).To(BeNil())
					if extra.QC.View > 0 {
						Expect(c.VerifyQC(extra.QC)).To(BeNil(), "the QC of the parent of block %d", number)
					}
					if extra.BlockView > prevExtra.BlockView+1 {
						skipped++
					}
					prevExtra = extra
				}
				Expect(skipped).To(BeNumerically(">", 0), "the views of the validator which is down went by a TC")

				Expect(nodes[1].Stop(ctx)).To(BeNil())
				alive = nodes[2:]
				time.Sleep(5 * time.Second)
				frozen := head(alive[0])
				time.Sleep(25 * time.Second)
				for _, n := range alive {
					Expect(head(n)).To(BeNumerically("<=", frozen+1), "%s made blocks without a quorum", n.Name)
				}
			})
		})
	}
})

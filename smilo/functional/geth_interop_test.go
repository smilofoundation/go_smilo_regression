package functional_test

import (
	"context"
	"crypto/ecdsa"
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
	"go-smilo/src/blockchain/regression/src/interop"
	"go-smilo/src/blockchain/regression/src/interop/dockernodes"
	"go-smilo/src/blockchain/smilobft/core/types"
)

// A go-smilo node on a chain which has `noSmiloPay` (an Ethereum chain: no SmiloPay, the accounts and the state roots
// of Ethereum) next to a real go-ethereum node of upstream (v1.17.11, which speaks eth/69 only and drives its chain
// through the Engine API). The two share a genesis file and a JWT secret. The blocks are made by the Engine API calls
// of a consensus client (interop.RPC.BuildBlock), because go-ethereum has no other way to make a block of a chain
// after the merge.
var _ = Describe("SFS-GETH: a go-smilo node next to go-ethereum of upstream", func() {
	var (
		ctx    = context.Background()
		cli    *docker.Client
		dir    *dockernodes.Dir
		geth   *dockernodes.Node
		smilo  *dockernodes.Node
		others []*dockernodes.Node
		key    *ecdsa.PrivateKey
		next   uint64 // the next nonce of the funded account
	)
	recipient := common.HexToAddress("0x0d3ab14bbad3d99f4203bd7a11acb94882050e7e")
	chainID := big.NewInt(dockernodes.ChainID)
	signer := types.LatestSignerForChainID(chainID)

	start := func(name, image, tag, syncMode string) *dockernodes.Node {
		node, err := dockernodes.Start(ctx, cli, dir, dockernodes.Spec{
			Name: name, Image: image, Tag: tag, Network: dockerNetwork.Name(), SyncMode: syncMode,
		})
		Expect(err).To(BeNil(), name)
		others = append(others, node)
		return node
	}
	startSmilo := func(name, syncMode string) *dockernodes.Node {
		return start(name, container.GetGoSmiloImage(), "latest", syncMode)
	}

	// a transaction of the funded account, with the next nonce
	tx := func(to *common.Address, value int64, data []byte, gas uint64) *types.Transaction {
		t, err := types.SignNewTx(key, signer, &types.DynamicFeeTx{
			ChainID: chainID, Nonce: next, GasTipCap: big.NewInt(1e9), GasFeeCap: big.NewInt(5e9),
			Gas: gas, To: to, Value: big.NewInt(value), Data: data,
		})
		Expect(err).To(BeNil())
		next++
		return t
	}
	send := func(node *dockernodes.Node, t *types.Transaction) {
		raw, err := t.MarshalBinary()
		Expect(err).To(BeNil())
		var hash common.Hash
		Expect(node.RPC.Call(ctx, &hash, "eth_sendRawTransaction", hexutil.Bytes(raw))).To(BeNil())
		Expect(hash).To(Equal(t.Hash()))
	}
	hasTx := func(node *dockernodes.Node, t *types.Transaction) bool {
		var got map[string]interface{}
		return node.RPC.Call(ctx, &got, "eth_getTransactionByHash", t.Hash()) == nil && got != nil
	}
	// the three kinds of transaction the specs use: a transfer, a creation which logs, a creation which reverts
	transfer := func() *types.Transaction { to := recipient; return tx(&to, 1000, nil, 21000) }
	logging := func() *types.Transaction { return tx(nil, 0, common.FromHex("0x60006000a000"), 100000) }
	reverting := func() *types.Transaction { return tx(nil, 0, common.FromHex("0x600060005260206000fd"), 100000) }

	// builds count blocks on geth after its head, the first ones with transactions (txs of them), and gives every
	// block to each of the followers when there are some. It returns the last block.
	build := func(count, withTxs int, followers ...*dockernodes.Node) *interop.Block {
		head, err := geth.RPC.BlockByNumber(ctx, "latest")
		Expect(err).To(BeNil())
		parent, stamp := head.Hash, head.Time
		if stamp == 0 {
			stamp = uint64(time.Now().Unix()) - 600
		}
		var last *interop.Block
		for i := 0; i < count; i++ {
			wait := 150 * time.Millisecond
			if i < withTxs {
				send(geth, transfer())
				send(geth, logging())
				send(geth, reverting())
				wait = time.Second
			}
			stamp += 2
			b, err := geth.Engine.BuildBlock(ctx, parent, stamp, common.Address{0xfe}, wait)
			Expect(err).To(BeNil(), "block %d", i+1)
			for _, f := range followers {
				status, err := f.Engine.NewPayload(ctx, b)
				Expect(err).To(BeNil())
				Expect(status.Status).To(Equal("VALID"), "%s, block %d: %s", f.Name, b.Number, status)
				status, err = f.Engine.SetHead(ctx, b.Hash)
				Expect(err).To(BeNil())
				Expect(status.Status).To(Equal("VALID"), "%s, head %d: %s", f.Name, b.Number, status)
			}
			parent, last = b.Hash, b
		}
		return last
	}
	header := func(node *dockernodes.Node, number string) map[string]interface{} {
		var h map[string]interface{}
		Expect(node.RPC.Call(ctx, &h, "eth_getBlockByNumber", number, false)).To(BeNil())
		Expect(h).NotTo(BeNil(), "%s has no block %s", node.Name, number)
		return h
	}
	sameBlock := func(a, b *dockernodes.Node, number string) {
		ha, hb := header(a, number), header(b, number)
		for _, field := range []string{"hash", "stateRoot", "receiptsRoot", "transactionsRoot", "gasUsed", "baseFeePerGas", "requestsHash"} {
			Expect(hb[field]).To(Equal(ha[field]), "block %s, %s", number, field)
		}
	}
	waitHead := func(node *dockernodes.Node, number uint64, timeout time.Duration) {
		_, err := node.RPC.WaitHead(ctx, number, timeout)
		Expect(err).To(BeNil(), node.Name)
	}

	BeforeEach(func() {
		var err error
		cli, err = docker.NewEnvClient()
		Expect(err).To(BeNil())
		dir, err = dockernodes.NewDir()
		Expect(err).To(BeNil())
		key, err = crypto.HexToECDSA(dockernodes.FundedKey)
		Expect(err).To(BeNil())

		others = nil
		geth = start("interop-geth", dockernodes.UpstreamImage, dockernodes.UpstreamTag, "full")
		smilo = startSmilo("interop-smilo", "full")
		var nonce hexutil.Uint64
		Expect(geth.RPC.Call(ctx, &nonce, "eth_getTransactionCount", crypto.PubkeyToAddress(key.PublicKey), "latest")).To(BeNil())
		next = uint64(nonce)

		// the go-smilo node dials go-ethereum
		Expect(smilo.AddPeer(ctx, geth)).To(BeNil())
		Expect(smilo.WaitPeers(ctx, 1, 30*time.Second)).To(BeNil())
		Expect(geth.WaitPeers(ctx, 1, 30*time.Second)).To(BeNil())
	})

	AfterEach(func() {
		if CurrentGinkgoTestDescription().Failed {
			for _, n := range others {
				fmt.Printf("---- log of %s\n%s\n", n.Name, n.Logs(ctx))
			}
		}
		for _, n := range others {
			_ = n.Stop(ctx)
		}
		dir.Remove()
	})

	It("SFS-GETH-01: the two have the same genesis block and speak eth/69 and snap/1", func() {
		Expect(header(smilo, "0x0")["hash"]).To(Equal(header(geth, "0x0")["hash"]), "the genesis hash")

		peers, err := smilo.Peers(ctx)
		Expect(err).To(BeNil())
		Expect(peers).To(HaveLen(1))
		Expect(peers[0].Name).To(ContainSubstring("Geth/v1.17.11"))
		Expect(peers[0].Caps).To(ContainElement("eth/69"))
		Expect(peers[0].Caps).To(ContainElement("snap/1"))
		Expect(peers[0].Protocols).To(ConsistOf("eth", "snap"))

		peers, err = geth.Peers(ctx)
		Expect(err).To(BeNil())
		Expect(peers).To(HaveLen(1))
		Expect(peers[0].Caps).To(ContainElements("eth/68", "eth/69", "snap/1"))
		Expect(peers[0].Protocols).To(ConsistOf("eth", "snap"))
	})

	It("SFS-GETH-02: a transaction goes both ways between them", func() {
		// first a block, so that both consider themselves synced (they do not take transactions before)
		build(1, 0, smilo)
		fromGeth, fromSmilo := transfer(), transfer()
		send(geth, fromGeth)
		send(smilo, fromSmilo)
		Eventually(func() bool { return hasTx(smilo, fromGeth) && hasTx(geth, fromSmilo) }, 30*time.Second, 500*time.Millisecond).
			Should(BeTrue(), "each node has the transaction which the other got")
	})

	It("SFS-GETH-03: go-smilo runs the blocks of go-ethereum to the same state", func() {
		// transfers, a creation with a log and a creation which reverts, in 4 blocks, given to go-smilo one by one
		last := build(4, 4, smilo)
		for n := uint64(1); n <= last.Number; n++ {
			sameBlock(geth, smilo, hexutil.EncodeUint64(n))
		}
		// the receipts
		var blk struct {
			Transactions []common.Hash `json:"transactions"`
		}
		Expect(geth.RPC.Call(ctx, &blk, "eth_getBlockByNumber", "0x1", false)).To(BeNil())
		Expect(blk.Transactions).To(HaveLen(3))
		for _, hash := range blk.Transactions {
			var a, b map[string]interface{}
			Expect(geth.RPC.Call(ctx, &a, "eth_getTransactionReceipt", hash)).To(BeNil())
			Expect(smilo.RPC.Call(ctx, &b, "eth_getTransactionReceipt", hash)).To(BeNil())
			for _, field := range []string{"status", "gasUsed", "cumulativeGasUsed", "effectiveGasPrice", "contractAddress", "logs", "logsBloom", "type"} {
				ja, _ := json.Marshal(a[field])
				jb, _ := json.Marshal(b[field])
				Expect(string(jb)).To(Equal(string(ja)), "receipt %s, %s", hash.Hex()[:10], field)
			}
		}
		// the fees: the block producer got the tip, the base fee is burned, and the sender and the recipient agree
		for _, account := range []common.Address{{0xfe}, recipient, crypto.PubkeyToAddress(key.PublicKey)} {
			var a, b hexutil.Big
			Expect(geth.RPC.Call(ctx, &a, "eth_getBalance", account, "latest")).To(BeNil())
			Expect(smilo.RPC.Call(ctx, &b, "eth_getBalance", account, "latest")).To(BeNil())
			Expect(b.ToInt()).To(Equal(a.ToInt()), "balance of %s", account.Hex())
		}
		var fee hexutil.Big
		Expect(smilo.RPC.Call(ctx, &fee, "eth_getBalance", common.Address{0xfe}, "latest")).To(BeNil())
		Expect(fee.ToInt().Sign()).To(Equal(1), "the block producer got the tips")
	})

	It("SFS-GETH-04: a new go-smilo node syncs the blocks of go-ethereum", func() {
		last := build(20, 6)
		fresh := startSmilo("interop-smilo-full", "full")
		Expect(fresh.AddPeer(ctx, geth)).To(BeNil())
		waitHead(fresh, last.Number, 90*time.Second)
		sameBlock(geth, fresh, hexutil.EncodeUint64(last.Number))
		sameBlock(geth, fresh, "0x7")
	})

	It("SFS-GETH-05: a new go-smilo node snap syncs the chain of go-ethereum (receipts, accounts, healing)", func() {
		last := build(80, 8)
		fresh := startSmilo("interop-smilo-snap", "snap")
		Expect(fresh.AddPeer(ctx, geth)).To(BeNil())
		waitHead(fresh, last.Number, 3*time.Minute)
		sameBlock(geth, fresh, hexutil.EncodeUint64(last.Number))
		for _, account := range []common.Address{{0xfe}, recipient, crypto.PubkeyToAddress(key.PublicKey)} {
			var a, b hexutil.Big
			Expect(geth.RPC.Call(ctx, &a, "eth_getBalance", account, "latest")).To(BeNil())
			Expect(fresh.RPC.Call(ctx, &b, "eth_getBalance", account, "latest")).To(BeNil())
			Expect(b.ToInt()).To(Equal(a.ToInt()), "balance of %s after the snap sync", account.Hex())
		}
		var code hexutil.Bytes // a system contract of the genesis, state which comes by the accounts range of snap
		Expect(fresh.RPC.Call(ctx, &code, "eth_getCode", common.HexToAddress("0x0000f90827f1c53a10cb7a02335b175320002935"), "latest")).To(BeNil())
		Expect(code).NotTo(BeEmpty())
	})

	It("SFS-GETH-06: go-ethereum runs a block which go-smilo built", func() {
		build(2, 0, smilo)
		t := transfer()
		send(smilo, t)

		head, err := smilo.RPC.BlockByNumber(ctx, "latest")
		Expect(err).To(BeNil())
		b, err := smilo.Engine.BuildBlock(ctx, head.Hash, head.Time+2, common.Address{0xfd}, time.Second)
		Expect(err).To(BeNil())

		status, err := geth.Engine.NewPayload(ctx, b)
		Expect(err).To(BeNil())
		Expect(status.Status).To(Equal("VALID"), status.String())
		status, err = geth.Engine.SetHead(ctx, b.Hash)
		Expect(err).To(BeNil())
		Expect(status.Status).To(Equal("VALID"), status.String())

		Expect(hasTx(geth, t)).To(BeTrue(), "the transaction is in the block")
		sameBlock(smilo, geth, hexutil.EncodeUint64(b.Number))
	})
})

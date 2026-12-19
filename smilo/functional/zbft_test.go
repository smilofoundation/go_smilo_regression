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
	"go-smilo/src/blockchain/smilobft/consensus/zbft/staking"
	"go-smilo/src/blockchain/smilobft/core/types"
	"go-smilo/src/blockchain/smilobft/crypto/blst"
	"go-smilo/src/blockchain/smilobft/params"
)

// A ZBFT network of four go-smilo validators in docker (the image of this tree): native staking, term keys, the engine transport.
var _ = Describe("SFS-ZBFT: the ZBFT consensus engine", func() {
	const (
		validators = 4
		epoch      = 30
		seat       = int64(1_000_000_000_000_000_000)
	)
	var (
		ctx     = context.Background()
		cli     *docker.Client
		dir     *dockernodes.Dir
		stakers []*ecdsa.PrivateKey // the account of each staker (it bonds, it gets the fees)
		seals   []*ecdsa.PrivateKey // the seal key of each validator, term 0
		nodes   []*dockernodes.Node
		all     []*dockernodes.Node
		funded  *ecdsa.PrivateKey
	)
	addr := func(k *ecdsa.PrivateKey) common.Address { return crypto.PubkeyToAddress(k.PublicKey) }

	// genesis writes the files of the nodes to the shared directory and returns the genesis
	prepare := func() []byte {
		chain := big.NewInt(dockernodes.ChainID)
		alloc := map[string]interface{}{addr(funded).Hex(): map[string]string{"balance": "0x100000000000000000000000000000000"}}
		var list []map[string]interface{}
		for i := 0; i < validators; i++ {
			nodeKey, err := crypto.GenerateKey()
			Expect(err).To(BeNil())
			bls, err := blst.RandKey() // the BLS key of the node: the BLS key of its term key 0
			Expect(err).To(BeNil())
			staker := addr(stakers[i])
			// the file of the node keys (autonitykeys): the node key and the BLS key as hex
			Expect(dir.WriteFile(fmt.Sprintf("zbft-%d.keys", i), []byte(hex.EncodeToString(crypto.FromECDSA(nodeKey))+hex.EncodeToString(bls.Marshal())))).To(BeNil())
			Expect(dir.WriteFile(fmt.Sprintf("zbft-%d.seal", i), []byte(hex.EncodeToString(crypto.FromECDSA(seals[i]))))).To(BeNil())

			sealAddr := addr(seals[i])
			pub := bls.PublicKey().Marshal()
			msg := staking.TermKeyMessage(chain, 0, staker, sealAddr, pub)
			sealSig, err := crypto.Sign(crypto.Keccak256(msg), seals[i])
			Expect(err).To(BeNil())
			// the key the staker bonded with is another BLS key (a BLS key is used once)
			stakerBLS, err := blst.RandKey()
			Expect(err).To(BeNil())
			sk := stakerBLS.PublicKey().Marshal()
			list = append(list, map[string]interface{}{
				"address": staker.Hex(), "seats": 1, "consensusKey": hexutil.Encode(sk),
				"pop": hexutil.Encode(stakerBLS.POPProof(staking.POPMessage(chain, staker, sk)).Marshal()),
				"termKeys": []map[string]interface{}{{
					"seal": sealAddr.Hex(), "bls": hexutil.Encode(pub), "pop": hexutil.Encode(bls.POPProof(msg).Marshal()), "sealSig": hexutil.Encode(sealSig),
				}},
			})
			alloc[staker.Hex()] = map[string]string{"balance": "0x100000000000000000000000000000000"}
		}
		raw, err := json.Marshal(map[string]interface{}{
			"config": map[string]interface{}{
				"chainId": dockernodes.ChainID, "homesteadBlock": 0, "eip150Block": 0, "eip155Block": 0, "eip158Block": 0,
				"byzantiumBlock": 0, "constantinopleBlock": 0, "petersburgBlock": 0,
				"isSmilo": true, "isGas": true, "isGasRefunded": false,
				"zbft": map[string]interface{}{
					"block-period": 1, "epoch-period": epoch, "seat-size": seat, "unbonding-period": 30,
					"transport": "engine", "term-length": 3000, "term-freeze": 60, "stakers": list,
					// the rules of the paper are on in all the specs: the chain of the specs is a chain which enforces them
					"slash-rule-bps": 2000, "innocence-window": 5, "accountability-range": 128, "accountability-delta": 5,
					// and so is the oracle (SFS-ZBFT-06), with a round of 10 blocks
					"oracle": map[string]interface{}{"symbols": []string{"AAA-USD"}, "vote-period": 10},
				},
			},
			"difficulty": "0x1", "gasLimit": "0x20000000", "alloc": alloc,
		})
		Expect(err).To(BeNil())
		return raw
	}
	start := func(i int) *dockernodes.Node {
		name := fmt.Sprintf("zbft-%d", i)
		node, err := dockernodes.Start(ctx, cli, dir, dockernodes.Spec{
			Name: name, Image: container.GetGoSmiloImage(), Tag: "latest", Network: dockerNetwork.Name(),
			Genesis: "zbft.json", Mine: true, APIs: "zbft",
			Args: []string{
				"--autonitykeys", "/work/" + name + ".keys",
				"--zbft.sealkey", "/work/" + name + ".seal",
				"--zbft.payout", addr(stakers[i]).Hex(),
			},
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
	send := func(from *ecdsa.PrivateKey, nonce uint64, to common.Address, value *big.Int, data []byte, gas uint64) common.Hash {
		signer := types.LatestSignerForChainID(big.NewInt(dockernodes.ChainID))
		tx, err := types.SignNewTx(from, signer, &types.LegacyTx{Nonce: nonce, GasPrice: big.NewInt(1e9), Gas: gas, To: &to, Value: value, Data: data})
		Expect(err).To(BeNil())
		raw, err := tx.MarshalBinary()
		Expect(err).To(BeNil())
		var hash common.Hash
		Expect(nodes[2].RPC.Call(ctx, &hash, "eth_sendRawTransaction", hexutil.Bytes(raw))).To(BeNil())
		return hash
	}
	receipt := func(hash common.Hash) map[string]interface{} {
		var r map[string]interface{}
		Eventually(func() error {
			r = nil
			for _, n := range nodes {
				var each map[string]interface{}
				if err := n.RPC.Call(ctx, &each, "eth_getTransactionReceipt", hash); err != nil || each == nil {
					return fmt.Errorf("no receipt on %s", n.Name)
				}
				r = each
			}
			return nil
		}, 2*time.Minute, time.Second).Should(BeNil())
		return r
	}

	BeforeEach(func() {
		var err error
		cli, err = docker.NewEnvClient()
		Expect(err).To(BeNil())
		dir, err = dockernodes.NewDir()
		Expect(err).To(BeNil())
		funded, err = crypto.HexToECDSA(dockernodes.FundedKey)
		Expect(err).To(BeNil())
		stakers, seals, nodes, all = nil, nil, nil, nil
		for i := 0; i < validators; i++ {
			s, err := crypto.GenerateKey()
			Expect(err).To(BeNil())
			stakers = append(stakers, s)
			k, err := crypto.GenerateKey()
			Expect(err).To(BeNil())
			seals = append(seals, k)
		}
		Expect(dir.WriteFile("zbft.json", prepare())).To(BeNil())
		for i := 0; i < validators; i++ {
			nodes = append(nodes, start(i))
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
			// the logs of the nodes are what says why: the containers are removed below
			for _, n := range all {
				var pool map[string]interface{}
				_ = n.RPC.Call(ctx, &pool, "txpool_status")
				logs := n.Logs(ctx)
				if len(logs) > 6000 {
					logs = logs[len(logs)-6000:]
				}
				fmt.Fprintf(GinkgoWriter, "=== %s txpool=%v\n%s\n", n.Name, pool, logs)
			}
		}
		for _, n := range all {
			_ = n.Stop(ctx)
		}
		dir.Remove()
	})

	It("SFS-ZBFT-01: the validators make blocks signed by their term keys, the same on every node, and a transaction is in them", func() {
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, 6, 3*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
		sealSet := map[common.Address]common.Address{}
		for i, k := range seals {
			sealSet[addr(k)] = addr(stakers[i])
		}
		for number := uint64(1); number <= 6; number++ {
			h0, hash0 := header(nodes[0], number)
			Expect(h0.Hash()).To(Equal(hash0), "block %d: the hash is the one of the whole header", number)
			Expect(h0.MixDigest).To(Equal(types.ZBFTDigest))
			signer, err := types.ECRecover(h0)
			Expect(err).To(BeNil())
			staker, ok := sealSet[signer]
			Expect(ok).To(BeTrue(), "block %d is sealed by %s which is not a term key of the genesis", number, signer.Hex())
			Expect(h0.Coinbase).To(Equal(staker), "the fees go to the staker of the key")
			for _, n := range nodes[1:] {
				_, hash := header(n, number)
				Expect(hash).To(Equal(hash0), "block %d on %s", number, n.Name)
			}
		}
		var committee struct {
			Members []struct{ Address common.Address }
		}
		Expect(nodes[0].RPC.Call(ctx, &committee, "zbft_getCommittee", "0x1")).To(BeNil())
		Expect(committee.Members).To(HaveLen(validators))
		for _, m := range committee.Members {
			_, ok := sealSet[m.Address]
			Expect(ok).To(BeTrue(), "the committee member %s is a term key", m.Address.Hex())
		}
		r := receipt(send(funded, 0, common.HexToAddress("0x0d3ab14bbad3d99f4203bd7a11acb94882050e7e"), big.NewInt(42), nil, 21000))
		Expect(r["status"]).To(Equal("0x1"))
	})

	It("SFS-ZBFT-02: a staker bonds a seat through a transaction to the staking account, and a bond of half a seat is refused", func() {
		_, err := nodes[0].RPC.WaitHead(ctx, 3, 3*time.Minute)
		Expect(err).To(BeNil())
		r := receipt(send(stakers[0], 0, params.ZBFTStakingAddress, big.NewInt(seat/2), []byte{0x01, 0x00}, 500000))
		Expect(r["status"]).To(Equal("0x0"), "half a seat is refused")
		r = receipt(send(stakers[0], 1, params.ZBFTStakingAddress, big.NewInt(seat), []byte{0x01, 0x00}, 500000))
		Expect(r["status"]).To(Equal("0x1"))
		for _, n := range nodes {
			var info struct{ Seats uint64 }
			Expect(n.RPC.Call(ctx, &info, "zbft_getStaker", addr(stakers[0]))).To(BeNil())
			Expect(info.Seats).To(Equal(uint64(2)), n.Name)
		}
	})

	It("SFS-ZBFT-03: every member reveals for the beacon in its window, and the seeds of the epochs are known and differ", func() {
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, epoch+3, 4*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
		var first struct {
			Seed    common.Hash
			Known   bool
			Reveals []uint64
			Pruned  bool
		}
		Expect(nodes[0].RPC.Call(ctx, &first, "zbft_getBeacon", 0)).To(BeNil())
		Expect(first.Known).To(BeTrue())
		// the reveals of a finished epoch are deleted from the state once the seed has them: they are read from the headers
		Expect(first.Pruned).To(BeTrue())
		Expect(first.Reveals).To(BeEmpty())
		revealed := map[uint64]bool{}
		for number := uint64(1); number <= epoch; number++ {
			var raw json.RawMessage
			Expect(nodes[0].RPC.Call(ctx, &raw, "eth_getBlockByNumber", hexutil.EncodeUint64(number), false)).To(BeNil())
			var h types.Header
			Expect(json.Unmarshal(raw, &h)).To(BeNil())
			if h.Reveal != nil {
				revealed[h.Reveal.Index] = true
			}
		}
		Expect(revealed).To(HaveLen(validators), "every member revealed in the epoch 0")
		seeds := map[common.Hash]bool{first.Seed: true}
		for e := 1; e <= 2; e++ {
			var info struct {
				Seed  common.Hash
				Known bool
			}
			Expect(nodes[1].RPC.Call(ctx, &info, "zbft_getBeacon", e)).To(BeNil())
			Expect(info.Known).To(BeTrue(), "the seed of the epoch %d", e)
			seeds[info.Seed] = true
		}
		Expect(seeds).To(HaveLen(3), "the seeds of the epochs 0, 1 and 2 differ")
		for _, n := range nodes {
			var missed uint64
			Expect(n.RPC.Call(ctx, &missed, "zbft_getMissed", addr(seals[0]))).To(BeNil())
			Expect(missed).To(BeZero())
		}
	})

	It("SFS-ZBFT-05: with the rules of the paper the chain records the hash of the committee of each epoch, an honest key is not accused, and a bad report is refused", func() {
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, epoch+3, 4*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
		// the hash is the one of the ordered seal addresses of the committee, the same on every node, for the epoch 0 (the genesis) and 1
		for e, first := range map[int]string{0: "0x1", 1: hexutil.EncodeUint64(epoch + 1)} {
			var committee struct {
				Members []struct{ Address common.Address }
			}
			Expect(nodes[0].RPC.Call(ctx, &committee, "zbft_getCommittee", first)).To(BeNil())
			Expect(committee.Members).To(HaveLen(validators))
			var seals []byte
			for _, m := range committee.Members {
				seals = append(seals, m.Address.Bytes()...)
			}
			for _, n := range nodes {
				var hash *common.Hash
				Expect(n.RPC.Call(ctx, &hash, "zbft_getCommitteeHash", e)).To(BeNil())
				Expect(hash).NotTo(BeNil(), "%s has no committee hash of the epoch %d", n.Name, e)
				Expect(*hash).To(Equal(crypto.Keccak256Hash(seals)), "the epoch %d on %s", e, n.Name)
			}
		}
		for _, k := range seals {
			var acc map[string]interface{}
			Expect(nodes[0].RPC.Call(ctx, &acc, "zbft_getAccusation", addr(k))).To(BeNil())
			Expect(acc).To(BeNil(), "no honest key is accused")
			var guilty bool
			Expect(nodes[0].RPC.Call(ctx, &guilty, "zbft_isGuilty", addr(k))).To(BeNil())
			Expect(guilty).To(BeFalse())
		}
		// a report of the rules which is not a report is refused, and costs only the gas of its sender
		r := receipt(send(stakers[0], 0, params.ZBFTStakingAddress, big.NewInt(0), []byte{0x06, 1, 2, 3}, 1_500_000))
		Expect(r["status"]).To(Equal("0x0"))
	})

	It("SFS-ZBFT-06: the stakers vote a price with commit and reveal, the chain aggregates it by seats, the outlier is fined and a call reads the price", func() {
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, 3, 3*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
		// the stakers 0 to 2 say 100, the staker 3 says 300 (an outlier)
		reports := func(i int) []staking.Report {
			p := int64(100)
			if i == 3 {
				p = 300
			}
			return []staking.Report{{Price: big.NewInt(p), Confidence: 100}}
		}
		pending := make([][]staking.Report, validators)
		salts := make([]common.Hash, validators)
		nonces := make([]uint64, validators)
		var last uint64
		for r := 0; r < 3; r++ {
			// a round is 10 blocks: the votes are sent at its start
			Eventually(func() uint64 { return head(nodes[0]) % 10 }, 2*time.Minute, 300*time.Millisecond).Should(BeNumerically("<=", 2))
			Eventually(func() uint64 { return head(nodes[0]) % 10 }, 2*time.Minute, 300*time.Millisecond).Should(BeNumerically(">=", 1))
			round := head(nodes[0])/10 + 1
			// the four votes are sent at once, then the receipts are read: sent one by one they could cross the end of the round
			hashes := make([]common.Hash, validators)
			for i := 0; i < validators; i++ {
				salt := common.BigToHash(big.NewInt(int64(1000)*int64(round) + int64(i)))
				next := reports(i)
				commit := staking.OracleCommit(big.NewInt(dockernodes.ChainID), addr(stakers[i]), salt, next)
				hashes[i] = send(stakers[i], nonces[i], params.ZBFTStakingAddress, big.NewInt(0), staking.EncodeOracleVote(0x07, commit, salts[i], pending[i]), 300_000)
				nonces[i]++
				pending[i], salts[i] = next, salt
			}
			for i := 0; i < validators; i++ {
				rec := receipt(hashes[i])
				Expect(rec["status"]).To(Equal("0x1"), "the vote of the staker %d in the round %d", i, round)
				bn, err := hexutil.DecodeUint64(rec["blockNumber"].(string))
				Expect(err).To(BeNil())
				Expect((bn-1)/10+1).To(Equal(round), "the vote is in its round")
			}
			last = round
		}
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, last*10+1, 3*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
		for _, n := range nodes {
			var pi map[string]interface{}
			Expect(n.RPC.Call(ctx, &pi, "zbft_getPrice", "AAA-USD")).To(BeNil())
			Expect(pi["success"]).To(Equal(true), n.Name)
			Expect(pi["price"]).To(Equal("0x64"), "the outlier is not in the price, on "+n.Name)
			var out hexutil.Bytes
			Expect(n.RPC.Call(ctx, &out, "eth_call", map[string]interface{}{
				"to": params.ZBFTStakingAddress, "data": hexutil.Encode(append([]byte{0x08, 7}, "AAA-USD"...)),
			}, "latest")).To(BeNil())
			Expect(out).To(HaveLen(128))
			Expect(new(big.Int).SetBytes(out[32:64]).Int64()).To(Equal(int64(100)), n.Name)
		}
		var st map[string]interface{}
		Expect(nodes[0].RPC.Call(ctx, &st, "zbft_getStaker", addr(stakers[3]))).To(BeNil())
		// the reveals of the two last rounds were aggregated: two fines of 10% of its seat (the cap)
		Expect(st["debtOracle"]).To(Equal(hexutil.EncodeBig(new(big.Int).Div(big.NewInt(seat), big.NewInt(5)))), "the outlier is fined")
		for i := 0; i < 3; i++ {
			Expect(nodes[0].RPC.Call(ctx, &st, "zbft_getStaker", addr(stakers[i]))).To(BeNil())
			Expect(st["debtOracle"]).To(Equal("0x0"), "the honest staker %d", i)
		}
		// and the keys of nobody are accused or guilty because of it
		for _, k := range seals {
			var guilty bool
			Expect(nodes[0].RPC.Call(ctx, &guilty, "zbft_isGuilty", addr(k))).To(BeNil())
			Expect(guilty).To(BeFalse())
		}
	})

	It("SFS-ZBFT-04: with one validator down the chain goes on, with two down it stops", func() {
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, 3, 3*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
		Expect(nodes[0].Stop(ctx)).To(BeNil())
		alive := nodes[1:]
		start := head(alive[0])
		for _, n := range alive {
			_, err := n.RPC.WaitHead(ctx, start+4, 3*time.Minute)
			Expect(err).To(BeNil(), n.Name)
		}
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

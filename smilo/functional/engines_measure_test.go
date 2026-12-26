package functional_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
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

// A measurement of the time from the send of a transaction to a receipt in a finalized block, for four validators of fasthotstuff, jolteon or
// tendermint in docker, with a delay on the network of each (go-smilo #212, "compare with the Jolteon engine and with the Tendermint engine
// on the same machines"). It is not a test of the chain: it is skipped unless ENGINES_MEASURE=1 (CI never sets it), and it prints what it
// measured.
//
//	ENGINES_MEASURE=1 ENGINES_MEASURE_CELLS=fasthotstuff:0,jolteon:0,tendermint:0 ENGINES_MEASURE_OUT=/path/out.jsonl SMILO_IMAGE_TAG=<tag> \
//	  go test -modfile=build/regression.mod -count=1 -v -timeout 6h ./src/blockchain/regression/smilo/functional/ -ginkgo.focus MEASURE-ENGINES
//
// A cell is "engine:delayMs". What is read, and what it is not:
//   - One transaction at a time from the funded account, sent to validator 0 after a random pause of up to one block period (so that the
//     send does not lock to the phase of the blocks). The time is taken by the client: before the send, when the receipt shows, and when the
//     block of the receipt is at or below the finalized block. Tendermint does not set the finalized block (a decided block is final): its
//     head is used. The chained engines set it when the block after is certified and the rounds are one after the other, so the gap
//     between the receipt and the finalized block is part of what is measured. The client polls every 20 ms.
//   - The delay is on the egress of each validator (netem, one shot container in its network namespace), with a jitter of a tenth of it. The
//     replies of the validator which the client polls cross that egress too, the requests do not: a call which does nothing
//     (eth_blockNumber, the median of 21) takes about the delay, and the cell reports it. The reading which ends a sample (the receipt, the
//     finalized block) came back over that egress once, so the latencies are given raw and with that one reply (the round trip measured)
//     taken off.
//   - Block time is whole seconds in all three engines (the period is at least one second), so the blocks a second say nothing about the
//     engine; the failed rounds of the cell are counted (a block which carries a TC, or has a round above 0) and a cell with any is
//     reported with its count.
//   - The chained engines write their safety data with fsync under the lock of the core on every vote, round change and proposal: the disk of
//     the host is part of their latency, and it is the same disk for the three engines here.
const engineSamples = 100

type engineCell struct {
	Engine  string
	DelayMs int
}

func parseEngineCells(spec string) []engineCell {
	var cells []engineCell
	for _, part := range strings.Split(spec, ",") {
		f := strings.Split(strings.TrimSpace(part), ":")
		if len(f) != 2 {
			continue
		}
		d, err := strconv.Atoi(f[1])
		if err != nil {
			continue
		}
		cells = append(cells, engineCell{Engine: f[0], DelayMs: d})
	}
	return cells
}

// chainUnderTest is what a cell needs of a chain: a call to validator 0, the container ids to shape, and a stop.
type chainUnderTest struct {
	call  func(result interface{}, method string, params ...interface{}) error
	ids   []string
	names []string
	stop  func()
	// finalizedIsHead is true for an engine which does not set the finalized block
	finalizedIsHead bool
	// funded is the key of the account which sends
	funded *ecdsa.PrivateKey
	// failedRound says whether the block was made after a failed round, from the raw block of eth_getBlockByNumber
	failedRound func(raw json.RawMessage) bool
}

var _ = Describe("MEASURE-ENGINES: time to a finalized receipt (a measurement, skipped unless ENGINES_MEASURE=1)", func() {
	var (
		ctx = context.Background()
		cli *docker.Client
	)

	genesisFor := func(engine string, keys []*ecdsa.PrivateKey, funded *ecdsa.PrivateKey) []byte {
		var vals []common.Address
		for _, k := range keys {
			vals = append(vals, crypto.PubkeyToAddress(k.PublicKey))
		}
		alloc := map[string]interface{}{crypto.PubkeyToAddress(funded.PublicKey).Hex(): map[string]string{"balance": "0x100000000000000000000000000000000"}}
		digest := types.FastHotStuffDigest
		if engine == "jolteon" {
			digest = types.JolteonDigest
		}
		raw, err := json.Marshal(map[string]interface{}{
			"config": map[string]interface{}{
				"chainId": dockernodes.ChainID, "homesteadBlock": 0, "eip150Block": 0, "eip155Block": 0, "eip158Block": 0,
				"byzantiumBlock": 0, "constantinopleBlock": 0, "petersburgBlock": 0,
				"isSmilo": true, "isGas": true, "isGasRefunded": true,
				engine: map[string]interface{}{"validators": vals, "block-period": 1, "round-timeout": 1500},
			},
			"extraData": hexutil.Encode(make([]byte, types.BFTExtraVanity)), "mixHash": digest.Hex(),
			"difficulty": "0x1", "gasLimit": "0x20000000", "alloc": alloc,
		})
		Expect(err).To(BeNil())
		return raw
	}

	// startChained starts four validators of fasthotstuff or jolteon (the same genesis but for the engine).
	startChained := func(engine string) *chainUnderTest {
		dir, err := dockernodes.NewDir()
		Expect(err).To(BeNil())
		funded, err := crypto.HexToECDSA(dockernodes.FundedKey)
		Expect(err).To(BeNil())
		var keys []*ecdsa.PrivateKey
		for i := 0; i < 4; i++ {
			k, _ := crypto.GenerateKey()
			keys = append(keys, k)
		}
		Expect(dir.WriteFile(engine+".json", genesisFor(engine, keys, funded))).To(BeNil())
		var nodes []*dockernodes.Node
		for i, k := range keys {
			n, err := dockernodes.Start(ctx, cli, dir, dockernodes.Spec{
				Name: fmt.Sprintf("m-%s-%d", engine, i), Image: container.GetGoSmiloImage(), Tag: container.GetGoSmiloTag(), Network: dockerNetwork.Name(),
				Genesis: engine + ".json", NodeKey: hex.EncodeToString(crypto.FromECDSA(k)), Mine: true, APIs: engine,
			})
			if n != nil {
				nodes = append(nodes, n)
			}
			Expect(err).To(BeNil())
		}
		stop := func() {
			var wg sync.WaitGroup
			for _, n := range nodes {
				wg.Add(1)
				go func(n *dockernodes.Node) { defer wg.Done(); _ = n.Stop(ctx) }(n)
			}
			wg.Wait()
			dir.Remove()
		}
		for i, n := range nodes {
			for _, other := range nodes[i+1:] {
				Expect(n.AddPeer(ctx, other)).To(BeNil())
			}
		}
		for _, n := range nodes {
			Expect(n.WaitPeers(ctx, 3, 2*time.Minute)).To(BeNil(), n.Name)
		}
		c := &chainUnderTest{funded: funded, stop: stop}
		c.call = func(result interface{}, method string, params ...interface{}) error {
			return nodes[0].RPC.Call(ctx, result, method, params...)
		}
		for _, n := range nodes {
			c.ids, c.names = append(c.ids, n.ID()), append(c.names, n.Name)
		}
		c.failedRound = func(raw json.RawMessage) bool {
			var h types.Header
			if json.Unmarshal(raw, &h) != nil {
				return false
			}
			if engine == "jolteon" {
				e, err := types.ExtractJolteonExtra(&h)
				return err == nil && e.TC != nil
			}
			e, err := types.ExtractFastHotStuffExtra(&h)
			return err == nil && e.TC != nil
		}
		return c
	}

	// startTendermint starts four validators of the Tendermint engine (the Autonity contract of the node).
	startTendermint := func() *chainUnderTest {
		key, _ := crypto.GenerateKey()
		bc, err := container.NewTendermintBlockchain(dockerNetwork, 4, crypto.PubkeyToAddress(key.PublicKey))
		Expect(err).To(BeNil())
		Expect(bc.Start(true)).To(BeNil())
		nodes := bc.Fullnodes()
		for _, n := range nodes {
			Expect(n.WaitForBlocks(2, 2*time.Minute)).To(BeNil())
		}
		rpcClient, err := nodes[0].DialRPC()
		Expect(err).To(BeNil())
		c := &chainUnderTest{funded: key, finalizedIsHead: true}
		c.stop = func() { rpcClient.Close(); _ = bc.Stop(true); bc.Finalize() }
		c.call = func(result interface{}, method string, params ...interface{}) error {
			return rpcClient.CallContext(ctx, result, method, params...)
		}
		for i, n := range nodes {
			c.ids, c.names = append(c.ids, n.ContainerID()), append(c.names, fmt.Sprintf("tendermint-%d", i))
		}
		c.failedRound = func(raw json.RawMessage) bool {
			var h struct {
				Round hexutil.Uint64 `json:"round"`
			}
			return json.Unmarshal(raw, &h) == nil && h.Round > 0
		}
		return c
	}

	number := func(c *chainUnderTest, tag string) (uint64, json.RawMessage, error) {
		var raw json.RawMessage
		if err := c.call(&raw, "eth_getBlockByNumber", tag, false); err != nil {
			return 0, nil, err
		}
		var h struct {
			Number *hexutil.Big `json:"number"`
		}
		if string(raw) == "null" || json.Unmarshal(raw, &h) != nil || h.Number == nil {
			return 0, nil, fmt.Errorf("no block %s", tag)
		}
		return h.Number.ToInt().Uint64(), raw, nil
	}

	runCell := func(cell engineCell) map[string]interface{} {
		for deadline := time.Now().Add(15 * time.Minute); time.Now().Before(deadline); time.Sleep(10 * time.Second) {
			if f := strings.Fields(loadAvg()); len(f) > 0 {
				if v, err := strconv.ParseFloat(strings.Replace(f[0], ",", ".", 1), 64); err == nil && v < 8 {
					break
				}
			}
		}
		loadAtStart := loadAvg()
		var c *chainUnderTest
		if cell.Engine == "tendermint" {
			c = startTendermint()
		} else {
			c = startChained(cell.Engine)
		}
		defer c.stop()
		progress("%s: chain started", cell.Engine)

		waitHead := func(n uint64, d time.Duration) {
			Eventually(func() uint64 { h, _, _ := number(c, "latest"); return h }, d, 500*time.Millisecond).Should(BeNumerically(">=", n))
		}
		waitHead(10, 3*time.Minute)

		// the delay, and the proof that it is there: the round trip of a call which does nothing
		rtt := func() float64 {
			var samples []float64
			for i := 0; i < 21; i++ {
				t0 := time.Now()
				var hex string
				_ = c.call(&hex, "eth_blockNumber")
				samples = append(samples, float64(time.Since(t0).Microseconds())/1000)
			}
			sort.Float64s(samples)
			return samples[len(samples)/2]
		}
		rttBefore := rtt()
		if cell.DelayMs > 0 {
			for i, id := range c.ids {
				args := []string{"qdisc", "replace", "dev", "eth0", "root", "netem", "delay", fmt.Sprintf("%dms", cell.DelayMs), fmt.Sprintf("%dms", cell.DelayMs/10)}
				Expect(inNetworkOfID(ctx, cli, id, c.names[i], nil, args)).To(BeNil())
			}
		}
		rttAfter := rtt()
		if cell.DelayMs > 0 {
			Expect(rttAfter).To(BeNumerically(">=", float64(cell.DelayMs)*0.8), "the delay did not reach the validator which the client polls")
		}
		// the chain settles with the delay on: 15 more blocks
		start, _, _ := number(c, "latest")
		waitHead(start+15, 6*time.Minute)

		var chainID hexutil.Big
		Expect(c.call(&chainID, "eth_chainId")).To(BeNil())
		signer := types.LatestSignerForChainID(chainID.ToInt())
		from := crypto.PubkeyToAddress(c.funded.PublicKey)
		to := common.HexToAddress("0x0d3ab14bbad3d99f4203bd7a11acb94882050e7e")
		var nonce hexutil.Uint64
		Expect(c.call(&nonce, "eth_getTransactionCount", from, "latest")).To(BeNil())

		firstBlock, _, _ := number(c, "latest")
		rnd := rand.New(rand.NewSource(int64(cell.DelayMs)*7919 + int64(len(cell.Engine))))
		var toReceipt, toFinal, gap []float64
		failedSamples := 0
		for i := 0; i < engineSamples; i++ {
			time.Sleep(time.Duration(rnd.Intn(1000)) * time.Millisecond) // a random phase against the blocks
			tx, err := types.SignNewTx(c.funded, signer, &types.LegacyTx{Nonce: uint64(nonce) + uint64(i), GasPrice: big.NewInt(1e9), Gas: 21000, To: &to, Value: big.NewInt(1)})
			Expect(err).To(BeNil())
			raw, err := tx.MarshalBinary()
			Expect(err).To(BeNil())
			t0 := time.Now()
			var hash common.Hash
			Expect(c.call(&hash, "eth_sendRawTransaction", hexutil.Bytes(raw))).To(BeNil())
			var block uint64
			for {
				var receipt struct {
					BlockNumber *hexutil.Big `json:"blockNumber"`
				}
				if err := c.call(&receipt, "eth_getTransactionReceipt", hash); err == nil && receipt.BlockNumber != nil {
					block = receipt.BlockNumber.ToInt().Uint64()
					break
				}
				if time.Since(t0) > 2*time.Minute {
					Fail(fmt.Sprintf("%s: no receipt after 2 minutes (sample %d)", cell.Engine, i))
				}
				time.Sleep(20 * time.Millisecond)
			}
			tReceipt := time.Since(t0)
			tag := "finalized"
			if c.finalizedIsHead {
				tag = "latest"
			}
			for {
				if n, _, err := number(c, tag); err == nil && n >= block {
					break
				}
				if time.Since(t0) > 3*time.Minute {
					Fail(fmt.Sprintf("%s: block %d never finalized (sample %d)", cell.Engine, block, i))
				}
				time.Sleep(20 * time.Millisecond)
			}
			tFinal := time.Since(t0)
			toReceipt = append(toReceipt, float64(tReceipt.Microseconds())/1000)
			toFinal = append(toFinal, float64(tFinal.Microseconds())/1000)
			gap = append(gap, float64((tFinal - tReceipt).Microseconds())/1000)
		}
		lastBlock, _, _ := number(c, "latest")
		// the failed rounds of the window, from the headers
		failedRounds := 0
		for n := firstBlock + 1; n <= lastBlock; n++ {
			if _, raw, err := number(c, hexutil.EncodeUint64(n)); err == nil && c.failedRound(raw) {
				failedRounds++
			}
		}
		_ = failedSamples
		summary := func(v []float64, off float64) map[string]float64 {
			w := make([]float64, len(v))
			for i, x := range v {
				w[i] = x - off
			}
			sort.Float64s(w)
			return map[string]float64{"min": w[0], "p50": percentile(w, 0.5), "p95": percentile(w, 0.95), "max": w[len(w)-1]}
		}
		reply := rttAfter // one reply over the shaped egress is in each reading; the request is not delayed
		return map[string]interface{}{
			"engine": cell.Engine, "delayMs": cell.DelayMs, "validators": 4, "samples": engineSamples, "loadAtStart": loadAtStart,
			"rttNoDelayMs": rttBefore, "rttMs": rttAfter,
			"msToReceiptRaw": summary(toReceipt, 0), "msToFinalRaw": summary(toFinal, 0),
			"msToReceiptLessReply": summary(toReceipt, reply), "msToFinalLessReply": summary(toFinal, reply),
			"msReceiptToFinal": summary(gap, 0),
			"blocksInWindow":   lastBlock - firstBlock, "failedRoundsInWindow": failedRounds,
		}
	}

	BeforeEach(func() {
		var err error
		cli, err = docker.NewEnvClient()
		Expect(err).To(BeNil())
	})

	It("MEASURE-ENGINES-01: the time to a finalized receipt for each cell of ENGINES_MEASURE_CELLS", func() {
		if os.Getenv("ENGINES_MEASURE") != "1" {
			Skip("a measurement: set ENGINES_MEASURE=1 (and ENGINES_MEASURE_CELLS, ENGINES_MEASURE_OUT) to run it")
		}
		cells := parseEngineCells(os.Getenv("ENGINES_MEASURE_CELLS"))
		Expect(cells).NotTo(BeEmpty(), "ENGINES_MEASURE_CELLS is a list like fasthotstuff:0,jolteon:100,tendermint:300")
		Expect(ensureNetemImage()).To(BeNil())
		var out *os.File
		if path := os.Getenv("ENGINES_MEASURE_OUT"); path != "" {
			var err error
			out, err = os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
			Expect(err).To(BeNil())
			defer out.Close()
		}
		for _, c := range cells {
			res := runCell(c)
			line, _ := json.Marshal(res)
			fmt.Println("MEASURE", string(line))
			if out != nil {
				out.Write(append(bytes.TrimSpace(line), '\n'))
			}
		}
	})
})

package functional_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types"
	dockercontainer "github.com/docker/docker/api/types/container"
	docker "github.com/docker/docker/client"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"

	"go-smilo/src/blockchain/regression/src/container"
	"go-smilo/src/blockchain/regression/src/interop/dockernodes"
	"go-smilo/src/blockchain/smilobft/consensus/zbft/staking"
	"go-smilo/src/blockchain/smilobft/crypto/blst"
)

// A measurement of a ZBFT committee of N validators in docker, with a delay and a loss added to the network of each of them. It is not a
// test of the chain: it is skipped unless ZBFT_MEASURE=1 (CI never sets it), and it prints what it measured.
//
//	ZBFT_MEASURE=1 ZBFT_MEASURE_CELLS=4:0,7:100,16:100:1 ZBFT_MEASURE_OUT=/path/out.jsonl \
//	  go test -mod=mod -modfile=build/regression.mod -count=1 -v -timeout 6h ./src/blockchain/regression/smilo/functional/ -ginkgo.focus MEASURE-ZBFT
//
// A cell is "validators:delayMs" or "validators:delayMs:lossPercent". The delay is on the egress of each validator (netem, through
// a one shot container which shares the network namespace of the validator), with a jitter of a tenth of it.
const (
	netemImage      = "zbft-netem:local"
	measureBlocks   = 100 // the blocks of a cell which are measured
	measureWarmup   = 20  // the blocks before the window
	measureEpoch    = 100
	measureParallel = 8 // validators started at once
)

type measureCell struct {
	N       int
	DelayMs int
	LossPct float64
}

func parseCells(spec string) []measureCell {
	var cells []measureCell
	for _, part := range strings.Split(spec, ",") {
		f := strings.Split(strings.TrimSpace(part), ":")
		if len(f) < 2 {
			continue
		}
		n, _ := strconv.Atoi(f[0])
		d, _ := strconv.Atoi(f[1])
		c := measureCell{N: n, DelayMs: d}
		if len(f) > 2 {
			c.LossPct, _ = strconv.ParseFloat(f[2], 64)
		}
		cells = append(cells, c)
	}
	return cells
}

// ensureNetemImage builds the image of the one shot container (alpine and tc) once: the first build needs the network.
func ensureNetemImage() error {
	if exec.Command("docker", "image", "inspect", netemImage).Run() == nil {
		return nil
	}
	cmd := exec.Command("docker", "build", "-t", netemImage, "-")
	cmd.Stdin = strings.NewReader("FROM alpine:3.20\nRUN apk add --no-cache iproute2-tc\nENTRYPOINT [\"tc\"]\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build of %s: %v: %s", netemImage, err, out)
	}
	return nil
}

// shape adds the delay and the loss to the network of the node: a container which shares its network namespace runs tc and ends.
func shape(ctx context.Context, n *dockernodes.Node, c measureCell) error {
	cli := n.Client()
	args := []string{"qdisc", "replace", "dev", "eth0", "root", "netem", "delay", fmt.Sprintf("%dms", c.DelayMs), fmt.Sprintf("%dms", c.DelayMs/10)}
	if c.LossPct > 0 {
		args = append(args, "loss", fmt.Sprintf("%g%%", c.LossPct))
	}
	created, err := cli.ContainerCreate(ctx, &dockercontainer.Config{Image: netemImage, Cmd: args},
		&dockercontainer.HostConfig{NetworkMode: dockercontainer.NetworkMode("container:" + n.ID()), CapAdd: []string{"NET_ADMIN"}}, nil, "")
	if err != nil {
		return err
	}
	defer cli.ContainerRemove(ctx, created.ID, types.ContainerRemoveOptions{Force: true})
	if err := cli.ContainerStart(ctx, created.ID, types.ContainerStartOptions{}); err != nil {
		return err
	}
	waitC, errC := cli.ContainerWait(ctx, created.ID, dockercontainer.WaitConditionNotRunning)
	select {
	case st := <-waitC:
		if st.StatusCode != 0 {
			return fmt.Errorf("tc ended with %d", st.StatusCode)
		}
	case err := <-errC:
		return err
	case <-time.After(time.Minute):
		return fmt.Errorf("tc did not end")
	}
	return nil
}

// usage is the cumulative cpu time (nanoseconds) and the bytes of eth0 of a container.
type usage struct{ CPU, Rx, Tx uint64 }

func readUsage(ctx context.Context, n *dockernodes.Node) (usage, error) {
	resp, err := n.Client().ContainerStats(ctx, n.ID(), false)
	if err != nil {
		return usage{}, err
	}
	defer resp.Body.Close()
	var st types.StatsJSON
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return usage{}, err
	}
	u := usage{CPU: st.CPUStats.CPUUsage.TotalUsage}
	for name, nw := range st.Networks {
		if name == "eth0" {
			u.Rx, u.Tx = nw.RxBytes, nw.TxBytes
		}
	}
	return u, nil
}

func loadAvg() string {
	data, _ := os.ReadFile("/proc/loadavg")
	f := strings.Fields(string(data))
	if len(f) >= 3 {
		return strings.Join(f[:3], " ")
	}
	return ""
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(float64(len(sorted)-1) * p)
	return sorted[i]
}

var _ = Describe("MEASURE-ZBFT: committee size and network delay (a measurement, skipped unless ZBFT_MEASURE=1)", func() {
	var (
		ctx = context.Background()
		cli *docker.Client
	)

	// runCell starts the committee of the cell, shapes the network, lets it make blocks and measures a window of them.
	runCell := func(c measureCell) map[string]interface{} {
		dir, err := dockernodes.NewDir()
		Expect(err).To(BeNil())
		defer dir.Remove()
		funded, err := crypto.HexToECDSA(dockernodes.FundedKey)
		Expect(err).To(BeNil())
		addr := func(k *ecdsa.PrivateKey) common.Address { return crypto.PubkeyToAddress(k.PublicKey) }
		chain := big.NewInt(dockernodes.ChainID)
		alloc := map[string]interface{}{addr(funded).Hex(): map[string]string{"balance": "0x100000000000000000000000000000000"}}
		var list []map[string]interface{}
		stakers := make([]*ecdsa.PrivateKey, c.N)
		for i := 0; i < c.N; i++ {
			stakers[i], _ = crypto.GenerateKey()
			seal, _ := crypto.GenerateKey()
			nodeKey, _ := crypto.GenerateKey()
			bls, err := blst.RandKey()
			Expect(err).To(BeNil())
			staker := addr(stakers[i])
			Expect(dir.WriteFile(fmt.Sprintf("zm-%d.keys", i), []byte(hex.EncodeToString(crypto.FromECDSA(nodeKey))+hex.EncodeToString(bls.Marshal())))).To(BeNil())
			Expect(dir.WriteFile(fmt.Sprintf("zm-%d.seal", i), []byte(hex.EncodeToString(crypto.FromECDSA(seal))))).To(BeNil())
			sealAddr := addr(seal)
			pub := bls.PublicKey().Marshal()
			msg := staking.TermKeyMessage(chain, 0, staker, sealAddr, pub)
			sealSig, err := crypto.Sign(crypto.Keccak256(msg), seal)
			Expect(err).To(BeNil())
			stakerBLS, err := blst.RandKey()
			Expect(err).To(BeNil())
			sk := stakerBLS.PublicKey().Marshal()
			list = append(list, map[string]interface{}{
				"address": staker.Hex(), "seats": 1, "consensusKey": hexutil.Encode(sk),
				"pop":      hexutil.Encode(stakerBLS.POPProof(staking.POPMessage(chain, staker, sk)).Marshal()),
				"termKeys": []map[string]interface{}{{"seal": sealAddr.Hex(), "bls": hexutil.Encode(pub), "pop": hexutil.Encode(bls.POPProof(msg).Marshal()), "sealSig": hexutil.Encode(sealSig)}},
			})
			alloc[staker.Hex()] = map[string]string{"balance": "0x100000000000000000000000000000000"}
		}
		raw, err := json.Marshal(map[string]interface{}{
			"config": map[string]interface{}{
				"chainId": dockernodes.ChainID, "homesteadBlock": 0, "eip150Block": 0, "eip155Block": 0, "eip158Block": 0,
				"byzantiumBlock": 0, "constantinopleBlock": 0, "petersburgBlock": 0, "isSmilo": true, "isGas": true, "isGasRefunded": false,
				"zbft": map[string]interface{}{
					"block-period": 1, "epoch-period": measureEpoch, "seat-size": 1_000_000_000_000_000_000, "unbonding-period": 10,
					"transport": "engine", "term-length": 3000, "term-freeze": 200, "stakers": list, "max-committee-size": 100,
				},
			},
			"difficulty": "0x1", "gasLimit": "0x20000000", "alloc": alloc,
		})
		Expect(err).To(BeNil())
		Expect(dir.WriteFile("zm.json", raw)).To(BeNil())

		nodes := make([]*dockernodes.Node, c.N)
		defer func() {
			for _, n := range nodes {
				if n != nil {
					_ = n.Stop(ctx)
				}
			}
		}()
		var wg sync.WaitGroup
		sem := make(chan struct{}, measureParallel)
		errs := make(chan error, c.N)
		for i := 0; i < c.N; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				name := fmt.Sprintf("zm-%d", i)
				n, err := dockernodes.Start(ctx, cli, dir, dockernodes.Spec{
					Name: name, Image: container.GetGoSmiloImage(), Tag: "latest", Network: dockerNetwork.Name(), Genesis: "zm.json", Mine: true, APIs: "zbft",
					Args: []string{"--autonitykeys", "/work/" + name + ".keys", "--zbft.sealkey", "/work/" + name + ".seal", "--zbft.payout", addr(stakers[i]).Hex(), "--maxpeers", "100"},
				})
				if err != nil {
					errs <- err
					return
				}
				nodes[i] = n
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			Expect(err).To(BeNil())
		}
		// the peers of a validator are static (the dropper keeps them). Up to 32 validators every one dials every other; from 64 each dials
		// the next 16 on a ring (so about 32 peers each), as a network of that size is not all to all (the default limit is 50 peers)
		reach := func(i int) []*dockernodes.Node {
			if c.N < 64 {
				return nodes[i+1:]
			}
			var out []*dockernodes.Node
			for k := 1; k <= 16; k++ {
				out = append(out, nodes[(i+k)%c.N])
			}
			return out
		}
		peerCount := c.N - 1
		if c.N >= 64 {
			peerCount = 24 // at least the 16 it dials and some of those which dial it: the wait below is for a quorum of them
		}
		for i, n := range nodes {
			for _, other := range reach(i) {
				// a node which is dialing many others can be slow to answer: the call is tried again (it is only a request to dial)
				var err error
				for try := 0; try < 6; try++ {
					if err = n.AddPeer(ctx, other); err == nil {
						break
					}
					time.Sleep(3 * time.Second)
				}
				if err != nil {
					fmt.Fprintf(GinkgoWriter, "=== %s did not answer (load %s): %v\n%s\n", n.Name, loadAvg(), err, n.Logs(ctx))
				}
				Expect(err).To(BeNil())
			}
		}
		for _, n := range nodes {
			Expect(n.WaitPeers(ctx, peerCount, 5*time.Minute)).To(BeNil(), n.Name)
		}
		// the time of a call of the RPC of the first validator (the reply leaves through its shaped network): it proves that the delay is on
		rpcMs := func() float64 {
			var ms []float64
			for i := 0; i < 15; i++ {
				t := time.Now()
				_, _ = nodes[0].RPC.HeadNumber(ctx)
				ms = append(ms, float64(time.Since(t).Microseconds())/1000)
			}
			sort.Float64s(ms)
			return ms[len(ms)/2]
		}
		unshaped := rpcMs()
		if c.DelayMs > 0 || c.LossPct > 0 {
			for _, n := range nodes {
				Expect(shape(ctx, n, c)).To(BeNil(), n.Name)
			}
		}

		result := map[string]interface{}{"validators": c.N, "delayMs": c.DelayMs, "lossPercent": c.LossPct, "epoch": measureEpoch, "blockPeriod": 1}
		result["rpcMsBeforeShaping"], result["rpcMsAfterShaping"] = unshaped, rpcMs()
		head := func() uint64 {
			h, err := nodes[0].RPC.HeadNumber(ctx)
			if err != nil {
				return 0
			}
			return h
		}
		waitFor := func(target uint64, limit time.Duration) bool {
			for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
				if head() >= target {
					return true
				}
			}
			return false
		}
		if !waitFor(measureWarmup, 10*time.Minute) {
			result["stalled"] = fmt.Sprintf("the chain was at block %d after 10 minutes of warm up", head())
			return result
		}

		// snapshot reads the usage of every validator at once (a read of the statistics of a container takes a second or two, so one after
		// the other they would be a window of their own) with the time each answered, and then the head
		type snap struct {
			u usage
			t time.Time
		}
		snapshot := func() ([]snap, uint64) {
			out := make([]snap, c.N)
			var swg sync.WaitGroup
			for i, n := range nodes {
				swg.Add(1)
				go func(i int, n *dockernodes.Node) {
					defer swg.Done()
					u, err := readUsage(ctx, n)
					Expect(err).To(BeNil())
					out[i] = snap{u, time.Now()}
				}(i, n)
			}
			swg.Wait()
			return out, head()
		}
		// the window: the head is polled every 100 ms, from the head right after the first snapshot to 100 blocks after it
		before, first := snapshot()
		last := first + measureBlocks
		result["loadBefore"] = loadAvg()
		started := time.Now()
		arrival := map[uint64]time.Time{}
		var seen uint64 = first
		for deadline := started.Add(20 * time.Minute); time.Now().Before(deadline) && seen < last; time.Sleep(100 * time.Millisecond) {
			now := time.Now()
			h := head()
			for ; seen < h && seen < last; seen++ {
				arrival[seen+1] = now
			}
		}
		result["loadAfter"] = loadAvg()
		measured := seen - first
		result["blocks"] = measured
		if measured < 2 {
			result["stalled"] = fmt.Sprintf("%d blocks in 20 minutes", measured)
			return result
		}
		after, headAfter := snapshot()
		wall := arrival[seen].Sub(arrival[first+1]).Seconds()
		result["blocksPerSecond"] = float64(measured-1) / wall
		var gaps []float64
		for k := first + 2; k <= seen; k++ {
			gaps = append(gaps, float64(arrival[k].Sub(arrival[k-1]).Milliseconds()))
		}
		sort.Float64s(gaps)
		result["gapMs"] = map[string]float64{"median": percentile(gaps, 0.5), "p95": percentile(gaps, 0.95), "max": gaps[len(gaps)-1]}

		// the rounds of the headers of the window
		moreRounds, maxRound := 0, uint64(0)
		for k := first + 1; k <= seen; k++ {
			var hd map[string]interface{}
			Expect(nodes[0].RPC.Call(ctx, &hd, "eth_getBlockByNumber", hexutil.EncodeUint64(k), false)).To(BeNil())
			if _, ok := hd["round"]; ok {
				result["headerHasRoundField"] = true
			}
			if r, ok := hd["round"].(string); ok {
				round, _ := hexutil.DecodeUint64(r)
				if round > 0 {
					moreRounds++
				}
				if round > maxRound {
					maxRound = round
				}
			}
		}
		result["blocksWithMoreThanOneRound"] = moreRounds
		result["maxRound"] = maxRound

		// what a validator used between the two snapshots: bytes of eth0 in and out for each block made in that time, and the cores it used
		span := float64(headAfter - first)
		var tx, rx, cpu []float64
		for i := range nodes {
			tx = append(tx, float64(after[i].u.Tx-before[i].u.Tx)/span)
			rx = append(rx, float64(after[i].u.Rx-before[i].u.Rx)/span)
			cpu = append(cpu, float64(after[i].u.CPU-before[i].u.CPU)/1e9/after[i].t.Sub(before[i].t).Seconds())
		}
		result["blocksInTheSnapshots"] = headAfter - first
		stat := func(v []float64) map[string]float64 {
			sort.Float64s(v)
			sum := 0.0
			for _, x := range v {
				sum += x
			}
			return map[string]float64{"mean": sum / float64(len(v)), "max": v[len(v)-1]}
		}
		result["bytesSentPerBlock"], result["bytesReceivedPerBlock"], result["coresUsed"] = stat(tx), stat(rx), stat(cpu)
		return result
	}

	BeforeEach(func() {
		var err error
		cli, err = docker.NewEnvClient()
		Expect(err).To(BeNil())
	})

	It("MEASURE-ZBFT-01: blocks, rounds, bytes and cpu for each cell of ZBFT_MEASURE_CELLS", func() {
		if os.Getenv("ZBFT_MEASURE") != "1" {
			Skip("a measurement: set ZBFT_MEASURE=1 (and ZBFT_MEASURE_CELLS, ZBFT_MEASURE_OUT) to run it")
		}
		cells := parseCells(os.Getenv("ZBFT_MEASURE_CELLS"))
		Expect(cells).NotTo(BeEmpty(), "ZBFT_MEASURE_CELLS is a list like 4:0,7:100,16:100:1")
		Expect(ensureNetemImage()).To(BeNil())
		var out *os.File
		if path := os.Getenv("ZBFT_MEASURE_OUT"); path != "" {
			var err error
			out, err = os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
			Expect(err).To(BeNil())
			defer out.Close()
		}
		for _, c := range cells {
			res := runCell(c)
			line, _ := json.Marshal(res)
			fmt.Fprintf(GinkgoWriter, "MEASURE %s\n", line)
			fmt.Println("MEASURE", string(line))
			if out != nil {
				out.Write(append(bytes.TrimSpace(line), '\n'))
			}
		}
	})
})

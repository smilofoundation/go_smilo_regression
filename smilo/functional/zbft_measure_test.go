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
	netemImage      = "zbft-netem:iproute2"
	measureBlocks   = 100 // the blocks of a cell which are measured
	measureWarmup   = 20  // the blocks before the window
	measureEpoch    = 100
	measureParallel = 8 // validators started at once (ZBFT_MEASURE_PARALLEL changes it)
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

// ensureNetemImage builds the image of the one shot container (alpine with iproute2: tc and ip) once: the first build needs the network.
func ensureNetemImage() error {
	if exec.Command("docker", "image", "inspect", netemImage).Run() == nil {
		return nil
	}
	cmd := exec.Command("docker", "build", "-t", netemImage, "-")
	cmd.Stdin = strings.NewReader("FROM alpine:3.20\nRUN apk add --no-cache iproute2\nENTRYPOINT [\"tc\"]\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build of %s: %v: %s", netemImage, err, out)
	}
	return nil
}

// shape adds the delay and the loss to the network of the node.
func shape(ctx context.Context, n *dockernodes.Node, c measureCell) error {
	args := []string{"qdisc", "replace", "dev", "eth0", "root", "netem", "delay", fmt.Sprintf("%dms", c.DelayMs), fmt.Sprintf("%dms", c.DelayMs/10)}
	if c.LossPct > 0 {
		args = append(args, "loss", fmt.Sprintf("%g%%", c.LossPct))
	}
	return inNetworkOf(ctx, n, nil, args)
}

// pinARP gives every node a permanent ARP entry for every other node of the cell. The table of the ARP entries is one for the whole host, all
// network namespaces together, with 1024 entries by default (net.ipv4.neigh.default.gc_thresh3): 48 validators which dial each other need about
// 1,200, the kernel logs "neighbour: arp_cache: neighbor table overflow!" and drops the packets, the RPC of a validator stops answering from
// the host and the peers never connect. A permanent entry does not count against the limit, and raising the limit needs root on the host.
func pinARP(ctx context.Context, nodes []*dockernodes.Node) error {
	macs := make([]string, len(nodes))
	for i, n := range nodes {
		info, err := n.Client().ContainerInspect(ctx, n.ID())
		if err != nil {
			return fmt.Errorf("inspect of %s: %v", n.Name, err)
		}
		for _, nw := range info.NetworkSettings.Networks {
			if nw.IPAddress == n.IP {
				macs[i] = nw.MacAddress
			}
		}
		if macs[i] == "" {
			return fmt.Errorf("%s has no MAC address on the network of %s", n.Name, n.IP)
		}
	}
	for i, n := range nodes {
		var script []string
		for k, o := range nodes {
			if k != i {
				script = append(script, fmt.Sprintf("ip neigh replace %s lladdr %s nud permanent dev eth0", o.IP, macs[k]))
			}
		}
		if len(script) == 0 {
			continue
		}
		if err := inNetworkOf(ctx, n, []string{"sh", "-ec"}, []string{strings.Join(script, "\n")}); err != nil {
			return fmt.Errorf("the ARP entries of %s: %v", n.Name, err)
		}
	}
	return nil
}

// inNetworkOf runs a command in a one shot container which shares the network namespace of the node (the entry point is tc when none is
// given), and waits until it ends.
func inNetworkOf(ctx context.Context, n *dockernodes.Node, entry, cmd []string) error {
	return inNetworkOfID(ctx, n.Client(), n.ID(), n.Name, entry, cmd)
}

// inNetworkOfID is inNetworkOf for a container which is not a dockernodes node (the Tendermint chain of the engine measurement).
func inNetworkOfID(ctx context.Context, cli *docker.Client, id, name string, entry, cmd []string) error {
	config := &dockercontainer.Config{Image: netemImage, Cmd: cmd}
	if entry != nil {
		config.Entrypoint = entry
	}
	created, err := cli.ContainerCreate(ctx, config,
		&dockercontainer.HostConfig{NetworkMode: dockercontainer.NetworkMode("container:" + id), CapAdd: []string{"NET_ADMIN"}}, nil, "")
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
			return fmt.Errorf("%v in the network of %s ended with %d", entry, name, st.StatusCode)
		}
	case err := <-errC:
		return err
	case <-time.After(time.Minute):
		return fmt.Errorf("%v in the network of %s did not end", entry, name)
	}
	return nil
}

// usage is the cumulative cpu time (nanoseconds) and the bytes of eth0 of a container.
type usage struct{ CPU, Rx, Tx, Mem uint64 }

func readUsage(ctx context.Context, n *dockernodes.Node) (usage, error) {
	return readUsageID(ctx, n.Client(), n.ID())
}

func readUsageID(ctx context.Context, cli *docker.Client, id string) (usage, error) {
	resp, err := cli.ContainerStats(ctx, id, false)
	if err != nil {
		return usage{}, err
	}
	defer resp.Body.Close()
	var st types.StatsJSON
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return usage{}, err
	}
	u := usage{CPU: st.CPUStats.CPUUsage.TotalUsage}
	// the memory of the processes, without the page cache, as `docker stats` does: cgroup v1 has the key `cache`, cgroup v2 has `inactive_file`
	// (the first version of this reading used `cache` only and on a cgroup v2 host it subtracted nothing)
	cache, ok := st.MemoryStats.Stats["cache"]
	if !ok {
		cache = st.MemoryStats.Stats["inactive_file"]
	}
	if used := st.MemoryStats.Usage; used > cache {
		u.Mem = used - cache
	}
	for name, nw := range st.Networks {
		if name == "eth0" {
			u.Rx, u.Tx = nw.RxBytes, nw.TxBytes
		}
	}
	return u, nil
}

var measureT0 = time.Now()

// progress prints a line with the seconds since the test started, at once (the report of a failed spec comes only at its end)
func progress(format string, a ...interface{}) {
	fmt.Fprintf(os.Stdout, "PROGRESS %6.0fs load %s: %s\n", time.Since(measureT0).Seconds(), loadAvg(), fmt.Sprintf(format, a...))
}

// measurePeerWait is how long a validator may take to reach its peers (ZBFT_MEASURE_PEERWAIT, minutes, 5 by default).
func measurePeerWait() time.Duration {
	if v, err := strconv.Atoi(os.Getenv("ZBFT_MEASURE_PEERWAIT")); err == nil && v > 0 {
		return time.Duration(v) * time.Minute
	}
	return 5 * time.Minute
}

func measureStartParallel() int {
	if v, err := strconv.Atoi(os.Getenv("ZBFT_MEASURE_PARALLEL")); err == nil && v > 0 {
		return v
	}
	return measureParallel
}

// measureCPUs and measureEnv are the limits of a validator when many of them share a host: ZBFT_MEASURE_CPUS (cores of each container, 0 for no
// limit) and ZBFT_MEASURE_GOMAXPROCS (the threads of the Go runtime of each node). A node which is given every core of the host spins on it while
// 64 of them start: the load average was 266 on 16 cores and the nodes stopped answering.
func measureCPUs() float64 {
	v, _ := strconv.ParseFloat(os.Getenv("ZBFT_MEASURE_CPUS"), 64)
	return v
}

func measureEnv() []string {
	if v := os.Getenv("ZBFT_MEASURE_GOMAXPROCS"); v != "" {
		return []string{"GOMAXPROCS=" + v}
	}
	return nil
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
		// a cell starts on a quiet host: the load average of one minute under 8, for at most 15 minutes (the cell of 40 validators once
		// started at 114: the stop of the cell before it was still going on); what it was at the start is in the result
		for deadline := time.Now().Add(15 * time.Minute); time.Now().Before(deadline); time.Sleep(10 * time.Second) {
			if f := strings.Fields(loadAvg()); len(f) > 0 {
				if v, err := strconv.ParseFloat(strings.Replace(f[0], ",", ".", 1), 64); err == nil && v < 8 {
					break
				}
			}
		}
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
			// all at once: a stop of each in turn takes up to 20 s each, which is 10 minutes for 32 validators
			var wg sync.WaitGroup
			for _, n := range nodes {
				if n != nil {
					wg.Add(1)
					go func(n *dockernodes.Node) { defer wg.Done(); _ = n.Stop(ctx) }(n)
				}
			}
			wg.Wait()
		}()
		var wg sync.WaitGroup
		sem := make(chan struct{}, measureStartParallel())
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
					CPUs: measureCPUs(), Env: measureEnv(),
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
		for _, n := range nodes {
			Expect(n.UseDirectRPC()).To(BeNil(), n.Name)
		}
		progress("%d containers started", c.N)
		Expect(pinARP(ctx, nodes)).To(BeNil())
		progress("ARP entries pinned")
		// the peers of a validator are static (the dropper keeps them). Up to 63 validators every one dials every other; from 64 each is static with
		// the 16 on each side on a ring (32 peers each), as a network of that size is not all to all (the default limit is 50 peers)
		reach := func(i int) []*dockernodes.Node {
			// both directions: a peer which dials a node and is not static on its side can be dropped by the dropper (eth/dropper.go)
			var out []*dockernodes.Node
			if c.N < 64 {
				for j, o := range nodes {
					if j != i {
						out = append(out, o)
					}
				}
				return out
			}
			for k := 1; k <= 16; k++ {
				out = append(out, nodes[(i+k)%c.N], nodes[(i-k+c.N)%c.N])
			}
			return out
		}
		peerCount := c.N - 1
		if c.N >= 64 {
			peerCount = 24 // of its 32 static peers (16 on each side of the ring): three quarters of them, which is enough for the chain, and the wait is for that
		}
		// the enode of each node once, then every node is asked to dial its list; 2 nodes are asked at a time, with a pause between calls
		urls := make([]string, len(nodes))
		for i, n := range nodes {
			var err error
			for try := 0; try < 6; try++ {
				if urls[i], err = n.EnodeURL(ctx); err == nil {
					break
				}
				time.Sleep(3 * time.Second)
			}
			Expect(err).To(BeNil(), n.Name)
		}
		progress("enodes read")
		index := map[*dockernodes.Node]int{}
		for i, n := range nodes {
			index[n] = i
		}
		dialErrs := make(chan error, len(nodes))
		dialSem := make(chan struct{}, 2)
		var dialWG sync.WaitGroup
		for i, n := range nodes {
			dialWG.Add(1)
			go func(i int, n *dockernodes.Node) {
				defer dialWG.Done()
				dialSem <- struct{}{}
				defer func() { <-dialSem }()
				for _, other := range reach(i) {
					// every node dials every other at the same time is a storm of handshakes: one call at a time for a node, with a pause between
					time.Sleep(150 * time.Millisecond)
					var err error
					// an overloaded host can take minutes to answer: the call is tried for 15 minutes
					for try := 0; try < 30; try++ {
						if err = n.AddPeerURL(ctx, urls[index[other]]); err == nil {
							break
						}
						time.Sleep(3 * time.Second)
					}
					if err != nil {
						logs := n.Logs(ctx)
						if len(logs) > 3000 {
							logs = logs[len(logs)-3000:]
						}
						progress("%s did not answer after %s: %v\n%s", n.Name, time.Since(measureT0).Round(time.Second), err, logs)
						if v, e := strconv.Atoi(os.Getenv("ZBFT_MEASURE_HOLD")); e == nil && v > 0 {
							progress("HOLD: %s stays for %d minutes with all nodes up (ZBFT_MEASURE_HOLD)", n.Name, v)
							time.Sleep(time.Duration(v) * time.Minute)
						}
						dialErrs <- fmt.Errorf("%s did not answer (load %s): %v", n.Name, loadAvg(), err)
						return
					}
				}
				progress("%s asked to dial %d peers", n.Name, len(reach(i)))
			}(i, n)
		}
		dialWG.Wait()
		progress("all dial lists given")
		close(dialErrs)
		for err := range dialErrs {
			Expect(err).To(BeNil())
		}
		for _, n := range nodes {
			err := n.WaitPeers(ctx, peerCount, measurePeerWait())
			if err != nil {
				logs := n.Logs(ctx)
				if len(logs) > 6000 {
					logs = logs[len(logs)-6000:]
				}
				fmt.Fprintf(GinkgoWriter, "=== %s: %v (load %s)\n%s\n", n.Name, err, loadAvg(), logs)
				// what the node has: its peers by name, and how many of the validators of the cell have this many
				if peers, perr := n.Peers(ctx); perr == nil {
					progress("%s has %d peers", n.Name, len(peers))
				} else {
					progress("%s: its peers can not be read: %v", n.Name, perr)
				}
				counts := []string{}
				for _, o := range nodes {
					if ps, perr := o.Peers(ctx); perr == nil {
						counts = append(counts, fmt.Sprintf("%s=%d", o.Name, len(ps)))
					} else {
						counts = append(counts, o.Name+"=?")
					}
				}
				progress("peer counts of all validators: %s", strings.Join(counts, " "))
				if v, e := strconv.Atoi(os.Getenv("ZBFT_MEASURE_HOLD")); e == nil && v > 0 {
					progress("HOLD: the nodes stay for %d minutes (ZBFT_MEASURE_HOLD)", v)
					time.Sleep(time.Duration(v) * time.Minute)
				}
			}
			Expect(err).To(BeNil(), n.Name)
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
		var mem []float64
		for i := range nodes {
			mem = append(mem, float64(after[i].u.Mem)/(1<<20))
		}
		result["memoryMiBPerValidator"] = stat(mem)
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

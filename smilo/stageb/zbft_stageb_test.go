package stageb_test

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	smiloutils "go-smilo/src/blockchain/smilobft/cmd/smiloutils/src"
	"go-smilo/src/blockchain/smilobft/consensus/zbft/stageb"
	"go-smilo/src/blockchain/smilobft/core/types"
	"go-smilo/src/blockchain/smilobft/crypto/blst"
	"go-smilo/src/blockchain/smilobft/params"
)

// Stage B of ZBFT on four go-smilo containers (the image of this tree) with REAL zero knowledge proofs: the seats are notes of the genesis, five
// registrations by the wallet make the keys of the term 1, the rotation is accepted, the term 1 is signed by the registered keys, and a
// deposit, an exit, a bond and an unshield are proved by the wallet and run by every node. The wallet and the test keys are built from the
// circuit module of the checkout (its own go.mod, gnark is not vendored: the build needs the Go toolchain and the network, as the e2e job).
const (
	validators  = 4
	keyedSeats  = 4
	totalSeats  = 7
	termLength  = 240
	termFreeze  = 60
	epochLength = 30
	seat        = int64(1_000_000_000_000_000_000)
	relayFee    = int64(1000)
	gasPrice    = int64(1_000_000_000)
)

// tools are the programs of the circuit module and the test keys, made once for the process.
type tools struct {
	dir    string
	wallet string
	keys   string
	count  int
}

var (
	toolsOnce sync.Once
	shared    *tools
	toolsErr  error
)

// imageTag is the tag of the go-smilo image the nodes run: "latest" (what `make docker-images` builds), or the tag of the environment
// variable ZBFT_IMAGE_TAG (an image of a mutant, or one which must not replace another on a shared docker daemon).
func imageTag() string {
	if t := os.Getenv("ZBFT_IMAGE_TAG"); t != "" {
		return t
	}
	return "latest"
}

// goSmiloRoot is the directory of the module go-smilo above this file.
func goSmiloRoot() string {
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Dir(file)
	for i := 0; i < 10; i++ {
		raw, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil && strings.HasPrefix(string(raw), "module go-smilo\n") {
			return dir
		}
		dir = filepath.Dir(dir)
	}
	return ""
}

func makeTools() (*tools, error) {
	root := goSmiloRoot()
	if root == "" {
		return nil, fmt.Errorf("the module go-smilo is not above the spec")
	}
	module := filepath.Join(root, "src/blockchain/smilobft/consensus/zbft/stageb/circuit")
	dir, err := os.MkdirTemp("", "stageb-spec")
	if err != nil {
		return nil, err
	}
	tl := &tools{dir: dir, wallet: filepath.Join(dir, "stagebwallet"), keys: filepath.Join(dir, "keys")}
	if err := os.MkdirAll(tl.keys, 0o700); err != nil {
		return tl, err
	}
	for name, bin := range map[string]string{"./cmd/stagebwallet": tl.wallet, "./cmd/devkeys": filepath.Join(dir, "devkeys")} {
		cmd := exec.Command("go", "build", "-o", bin, name)
		cmd.Dir = module
		cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
		if out, err := cmd.CombinedOutput(); err != nil {
			return tl, fmt.Errorf("go build %s in the circuit module (it needs its own dependencies, so the network): %v\n%s", name, err, out)
		}
	}
	if out, err := exec.Command(filepath.Join(dir, "devkeys"), tl.keys).CombinedOutput(); err != nil {
		return tl, fmt.Errorf("devkeys: %v\n%s", err, out)
	}
	return tl, nil
}

func (tl *tools) path(name string) string {
	tl.count++
	return filepath.Join(tl.dir, fmt.Sprintf("%03d-%s", tl.count, name))
}

func (tl *tools) wallet_(args ...string) string {
	out, err := exec.Command(tl.wallet, args...).CombinedOutput()
	Expect(err).To(BeNil(), "stagebwallet %s\n%s", strings.Join(args, " "), out)
	return string(out)
}

func (tl *tools) keyBlob(name string) hexutil.Bytes {
	raw, err := os.ReadFile(filepath.Join(tl.keys, name+".nodevk"))
	Expect(err).To(BeNil())
	b, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	Expect(err).To(BeNil())
	return b
}

func (tl *tools) writeKey(name string, k *smiloutils.StageBKeyFile) string {
	p := tl.path(name)
	raw, err := json.Marshal(k)
	Expect(err).To(BeNil())
	Expect(os.WriteFile(p, raw, 0o600)).To(BeNil())
	return p
}

func keyFileOf(seal *ecdsa.PrivateKey, bls blst.SecretKey) *smiloutils.StageBKeyFile {
	k := &smiloutils.StageBKeyFile{Seal: crypto.PubkeyToAddress(seal.PublicKey), SealKey: crypto.FromECDSA(seal), BLS: bls.PublicKey().Marshal(), BLSKey: bls.Marshal()}
	kh, err := stageb.KeyHash(k.Seal, k.BLS)
	Expect(err).To(BeNil())
	k.KeyHash = common.Hash(kh.Bytes())
	return k
}

// stageBNow is the part of zbft_getStageB the spec looks at.
type stageBNow struct {
	NoteCount    hexutil.Uint64            `json:"noteCount"`
	Live         hexutil.Uint64            `json:"live"`
	JudgedCount  hexutil.Uint64            `json:"judgedCount"`
	Shielded     *hexutil.Big              `json:"shielded"`
	Term         hexutil.Uint64            `json:"term"`
	NewNotesOpen bool                      `json:"newNotesOpen"`
	Gas          map[string]hexutil.Uint64 `json:"gas"`
	Registration struct {
		Term       hexutil.Uint64 `json:"term"`
		Open       bool           `json:"open"`
		CloseBlock hexutil.Uint64 `json:"closeBlock"`
	} `json:"registration"`
}

type rotation struct {
	State string `json:"state"`
	Keys  uint64 `json:"keys"`
	Named uint64 `json:"named"`
}

var stageBLeafTopic = common.HexToHash("0xe5da40c4b13b103f0d3b41656cc49c4c65437f8837275cb708f2946416290771")

type receiptOf struct {
	Status      hexutil.Uint64 `json:"status"`
	BlockNumber *hexutil.Big   `json:"blockNumber"`
	GasUsed     hexutil.Uint64 `json:"gasUsed"`
	Logs        []struct {
		Address common.Address `json:"address"`
		Topics  []common.Hash  `json:"topics"`
		Data    hexutil.Bytes  `json:"data"`
	} `json:"logs"`
}

func (r *receiptOf) leaves() []common.Hash {
	var out []common.Hash
	for _, l := range r.Logs {
		if len(l.Topics) > 0 && l.Topics[0] == stageBLeafTopic {
			out = append(out, common.BytesToHash(l.Data))
		}
	}
	return out
}

var _ = Describe("SFS-ZBFT-07: ZBFT stage B, seats as notes and real proofs", func() {
	var (
		ctx      = context.Background()
		cli      *docker.Client
		dir      *dockernodes.Dir
		tl       *tools
		nodes    []*dockernodes.Node
		all      []*dockernodes.Node
		funded   *ecdsa.PrivateKey // the relayer: it sends every operation and is paid the relay fee
		funded2  *ecdsa.PrivateKey // another account: a wrong sender, and the depositor
		seals    []*ecdsa.PrivateKey
		key0     []*smiloutils.StageBKeyFile // the key of the term 0 of each node, the key of its seat
		next     []*smiloutils.StageBKeyFile // the key of the term 1 of each node
		fifth    *smiloutils.StageBKeyFile   // a key of no node, the fifth of the term 1
		seatNote []string                    // the note file of each of the seven genesis seats (0-3 hold the keys of the term 0, 4-6 none)
		chain    = big.NewInt(dockernodes.ChainID)
	)
	addr := func(k *ecdsa.PrivateKey) common.Address { return crypto.PubkeyToAddress(k.PublicKey) }

	// genesis writes the files of the nodes to the shared directory and returns the genesis
	prepare := func() []byte {
		z := &params.ZBFTConfig{BlockPeriod: 1, EpochPeriod: epochLength, Transport: "engine", TermLength: termLength, TermFreeze: termFreeze,
			UnbondingPeriod: 10, SeatSize: big.NewInt(seat), RewardShareBps: 10000, MinSample: 8}
		b := &params.ZBFTStageB{RelayFee: big.NewInt(relayFee), SeatFloorBps: 8000, RegMargin: 10, SettleBlocks: 20}
		b.Keys = params.ZBFTStageBKeys{Register: tl.keyBlob("register"), Deposit: tl.keyBlob("deposit"), Exit: tl.keyBlob("exit"),
			Bond: tl.keyBlob("bond"), Unshield: tl.keyBlob("unshield")}
		genesisSeat := func(keyFile string) (note string, commit common.Hash) {
			note, commitFile := tl.path("seat.json"), tl.path("commit.txt")
			args := []string{"genesis-seat", "-seat-size", fmt.Sprint(seat), "-note-out", note, "-out", commitFile}
			if keyFile == "" {
				args = append(args, "-no-key")
			} else {
				args = append(args, "-key", keyFile)
			}
			tl.wallet_(args...)
			raw, err := os.ReadFile(commitFile)
			Expect(err).To(BeNil())
			return note, common.HexToHash(strings.TrimSpace(string(raw)))
		}
		alloc := map[string]interface{}{
			addr(funded).Hex():  map[string]string{"balance": "0x100000000000000000000000000000000"},
			addr(funded2).Hex(): map[string]string{"balance": "0x100000000000000000000000000000000"},
		}
		for i := 0; i < validators; i++ {
			nodeKey, err := crypto.GenerateKey()
			Expect(err).To(BeNil())
			bls, err := blst.RandKey() // the BLS key of the node: the BLS key of its term key 0
			Expect(err).To(BeNil())
			Expect(dir.WriteFile(fmt.Sprintf("zbftb-%d.keys", i), []byte(hex.EncodeToString(crypto.FromECDSA(nodeKey))+hex.EncodeToString(bls.Marshal())))).To(BeNil())
			Expect(dir.WriteFile(fmt.Sprintf("zbftb-%d.seal", i), []byte(hex.EncodeToString(crypto.FromECDSA(seals[i]))))).To(BeNil())
			nextSeal, err := crypto.GenerateKey()
			Expect(err).To(BeNil())
			nextBLS, err := blst.RandKey()
			Expect(err).To(BeNil())
			raw, err := json.Marshal([]map[string]interface{}{{"term": 1, "seal": hexutil.Encode(crypto.FromECDSA(nextSeal)), "bls": hexutil.Encode(nextBLS.Marshal())}})
			Expect(err).To(BeNil())
			Expect(dir.WriteFile(fmt.Sprintf("zbftb-%d.termkeys", i), raw)).To(BeNil())
			key0 = append(key0, keyFileOf(seals[i], bls))
			next = append(next, keyFileOf(nextSeal, nextBLS))
			note, commit := genesisSeat(tl.writeKey("key0.json", key0[i]))
			seatNote = append(seatNote, note)
			entry, err := key0[i].GenesisNote(chain, commit)
			Expect(err).To(BeNil())
			b.Notes = append(b.Notes, *entry)
		}
		for i := keyedSeats; i < totalSeats; i++ {
			note, commit := genesisSeat("")
			seatNote = append(seatNote, note)
			b.Notes = append(b.Notes, params.ZBFTStageBNote{Commit: commit.Bytes()})
		}
		fifthSeal, err := crypto.GenerateKey()
		Expect(err).To(BeNil())
		fifthBLS, err := blst.RandKey()
		Expect(err).To(BeNil())
		fifth = keyFileOf(fifthSeal, fifthBLS)
		z.StageB = b
		Expect(z.Check()).To(BeNil())
		zraw, err := json.Marshal(z)
		Expect(err).To(BeNil())
		var zbftConfig map[string]interface{}
		Expect(json.Unmarshal(zraw, &zbftConfig)).To(BeNil())
		raw, err := json.Marshal(map[string]interface{}{
			"config": map[string]interface{}{
				"chainId": dockernodes.ChainID, "homesteadBlock": 0, "eip150Block": 0, "eip155Block": 0, "eip158Block": 0,
				"byzantiumBlock": 0, "constantinopleBlock": 0, "petersburgBlock": 0,
				"isSmilo": true, "isGas": true, "isGasRefunded": false,
				"zbft": zbftConfig,
			},
			"difficulty": "0x1", "gasLimit": "0x20000000", "alloc": alloc,
		})
		Expect(err).To(BeNil())
		return raw
	}
	start := func(i int) *dockernodes.Node {
		name := fmt.Sprintf("zbftb-%d", i)
		node, err := dockernodes.Start(ctx, cli, dir, dockernodes.Spec{
			Name: name, Image: container.GetGoSmiloImage(), Tag: imageTag(), Network: dockerNetwork.Name(),
			Genesis: "zbftb.json", Mine: true, APIs: "zbft",
			Args: []string{
				"--autonitykeys", "/work/" + name + ".keys",
				"--zbft.sealkey", "/work/" + name + ".seal",
				"--zbft.keys", "/work/" + name + ".termkeys",
			},
		})
		Expect(err).To(BeNil(), name)
		all = append(all, node)
		return node
	}
	head := func(n *dockernodes.Node) uint64 {
		h, err := n.RPC.HeadNumber(ctx)
		Expect(err).To(BeNil())
		return h
	}
	waitHead := func(height uint64, within time.Duration) {
		for _, n := range nodes {
			_, err := n.RPC.WaitHead(ctx, height, within)
			Expect(err).To(BeNil(), "%s did not reach the block %d", n.Name, height)
		}
	}
	header := func(n *dockernodes.Node, number uint64) (*types.Header, common.Hash) {
		var raw json.RawMessage
		Expect(n.RPC.Call(ctx, &raw, "eth_getBlockByNumber", hexutil.EncodeUint64(number), false)).To(BeNil())
		Expect(string(raw)).NotTo(Equal("null"), "%s has no block %d", n.Name, number)
		var h types.Header
		Expect(json.Unmarshal(raw, &h)).To(BeNil())
		var named struct{ Hash common.Hash }
		Expect(json.Unmarshal(raw, &named)).To(BeNil())
		return &h, named.Hash
	}
	stageBOf := func(n *dockernodes.Node, at interface{}) stageBNow {
		var s stageBNow
		if at == nil {
			Expect(n.RPC.Call(ctx, &s, "zbft_getStageB")).To(BeNil())
		} else {
			Expect(n.RPC.Call(ctx, &s, "zbft_getStageB", at)).To(BeNil())
		}
		return s
	}
	nonceOf := func(a common.Address) uint64 {
		var c hexutil.Uint64
		Expect(nodes[0].RPC.Call(ctx, &c, "eth_getTransactionCount", a, "pending")).To(BeNil())
		return uint64(c)
	}
	balanceAt := func(a common.Address, block uint64) *big.Int {
		var b hexutil.Big
		Expect(nodes[0].RPC.Call(ctx, &b, "eth_getBalance", a, hexutil.EncodeUint64(block))).To(BeNil())
		return b.ToInt()
	}
	// submit signs a call to the staking account with a key of the spec and sends it to a node
	submit := func(from *ecdsa.PrivateKey, nonce uint64, value *big.Int, gas uint64, data []byte) (common.Hash, error) {
		signer := types.LatestSignerForChainID(chain)
		to := params.ZBFTStakingAddress
		tx, err := types.SignNewTx(from, signer, &types.LegacyTx{Nonce: nonce, GasPrice: big.NewInt(gasPrice), Gas: gas, To: &to, Value: value, Data: data})
		Expect(err).To(BeNil())
		raw, err := tx.MarshalBinary()
		Expect(err).To(BeNil())
		var hash common.Hash
		err = nodes[2].RPC.Call(ctx, &hash, "eth_sendRawTransaction", hexutil.Bytes(raw))
		return hash, err
	}
	// mined waits for the receipt on every node and checks the status
	mined := func(hash common.Hash, status uint64) *receiptOf {
		var first *receiptOf
		for _, n := range nodes {
			n := n
			var r *receiptOf
			Eventually(func() error {
				r = nil
				if err := n.RPC.Call(ctx, &r, "eth_getTransactionReceipt", hash); err != nil {
					return err
				}
				if r == nil || r.BlockNumber == nil {
					return fmt.Errorf("not mined yet on %s", n.Name)
				}
				return nil
			}, 3*time.Minute, time.Second).Should(BeNil())
			Expect(uint64(r.Status)).To(Equal(status), "status on %s", n.Name)
			if first == nil {
				first = r
			} else {
				Expect(r.BlockNumber.ToInt()).To(Equal(first.BlockNumber.ToInt()), "the same block on %s", n.Name)
				Expect(r.GasUsed).To(Equal(first.GasUsed), "the same gas used on %s", n.Name)
				Expect(r.leaves()).To(Equal(first.leaves()), "the same leaves on %s", n.Name)
			}
		}
		return first
	}
	fetch := func(from *dockernodes.Node) string {
		out := tl.path("chain.json")
		tl.wallet_("fetch", "-rpc", from.RPC.URL, "-out", out)
		return out
	}
	readHex := func(file string) []byte {
		raw, err := os.ReadFile(file)
		Expect(err).To(BeNil())
		b, err := hexutil.Decode(strings.TrimSpace(string(raw)))
		Expect(err).To(BeNil())
		return b
	}
	valueOf := func(file string) *big.Int {
		var nf struct{ Value *struct{ Value string } }
		raw, err := os.ReadFile(file)
		Expect(err).To(BeNil())
		Expect(json.Unmarshal(raw, &nf)).To(BeNil())
		Expect(nf.Value).NotTo(BeNil())
		v, ok := new(big.Int).SetString(nf.Value.Value, 10)
		Expect(ok).To(BeTrue())
		return v
	}

	BeforeEach(func() {
		toolsOnce.Do(func() { shared, toolsErr = makeTools() })
		Expect(toolsErr).To(BeNil())
		tl = shared
		var err error
		cli, err = docker.NewEnvClient()
		Expect(err).To(BeNil())
		dir, err = dockernodes.NewDir()
		Expect(err).To(BeNil())
		funded, err = crypto.HexToECDSA(dockernodes.FundedKey)
		Expect(err).To(BeNil())
		funded2, err = crypto.HexToECDSA(dockernodes.FundedKey2)
		Expect(err).To(BeNil())
		nodes, all, seals, key0, next, seatNote = nil, nil, nil, nil, nil, nil
		for i := 0; i < validators; i++ {
			k, err := crypto.GenerateKey()
			Expect(err).To(BeNil())
			seals = append(seals, k)
		}
		Expect(dir.WriteFile("zbftb.json", prepare())).To(BeNil())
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
		if dir != nil {
			dir.Remove()
		}
	})

	It("SFS-ZBFT-07: real proofs register the keys of the term 1, the rotation is accepted, the term 1 is signed by them, and a deposit, an exit, a bond and an unshield are proved and run by every node", func() {
		relayer := addr(funded)
		fee := big.NewInt(relayFee)
		seatBig := big.NewInt(seat)

		// ---- the term 0: seven seats, four keyed, the committee of the four keys of the notes of the genesis
		waitHead(4, 3*time.Minute)
		info := stageBOf(nodes[0], nil)
		Expect(uint64(info.NoteCount)).To(Equal(uint64(totalSeats)))
		Expect(uint64(info.Live)).To(Equal(uint64(totalSeats)))
		Expect(uint64(info.Term)).To(Equal(uint64(0)))
		Expect(info.Registration.Open).To(BeTrue())
		closeBlock := uint64(info.Registration.CloseBlock)
		Expect(closeBlock).To(Equal(uint64(termLength+1-termFreeze)), "the registration for the term 1 closes 60 blocks before it starts: the block 181 is the first refused")
		gas := info.Gas
		Expect(gas["register"]).NotTo(BeZero())
		termZero := map[common.Address]bool{}
		for _, k := range seals {
			termZero[addr(k)] = true
		}
		for number := uint64(1); number <= 4; number++ {
			h, hash := header(nodes[0], number)
			signer, err := types.ECRecover(h)
			Expect(err).To(BeNil())
			Expect(termZero[signer]).To(BeTrue(), "block %d is signed by %s, which is no key of the notes of the genesis", number, signer.Hex())
			for _, n := range nodes[1:] {
				_, other := header(n, number)
				Expect(other).To(Equal(hash), "block %d on %s", number, n.Name)
			}
		}

		// ---- five registrations for the term 1, proved from one read of the chain: the next keys of the four nodes (the first three by their own
		// seats, the fourth by a seat with no key) and a fifth key of no node (by another seat with no key). The keyed seat 3 does not register:
		// it exits later.
		chain0 := fetch(nodes[2])
		type reg struct {
			note string
			key  *smiloutils.StageBKeyFile
			data []byte
		}
		regs := []reg{{note: seatNote[0], key: next[0]}, {note: seatNote[1], key: next[1]}, {note: seatNote[2], key: next[2]},
			{note: seatNote[4], key: next[3]}, {note: seatNote[5], key: fifth}}
		prove := func(r *reg) {
			keyFile := tl.writeKey("next.json", r.key)
			prepared, noteOut := tl.path("prepared.json"), tl.path("seat-new.json")
			tl.wallet_("register", "-chain", chain0, "-keys", tl.keys, "-note", r.note, "-key", keyFile, "-term", "1",
				"-relayer", relayer.Hex(), "-note-out", noteOut, "-out", prepared)
			var prep smiloutils.PreparedRegister
			raw, err := os.ReadFile(prepared)
			Expect(err).To(BeNil())
			Expect(json.Unmarshal(raw, &prep)).To(BeNil())
			r.data, err = smiloutils.RegisterCalldata(r.key, chain, &prep)
			Expect(err).To(BeNil())
		}
		for i := range regs {
			prove(&regs[i])
		}
		// a sixth proof, from the same read: the seat 6 registers the key of node 0 again, which the chain refuses once the first
		// registration of it is mined (a seal address registers once; the proof itself is valid and its nullifier is not spent)
		reused := reg{note: seatNote[6], key: next[0]}
		prove(&reused)
		// the five proofs took a while: the window must still be open for the sends, or the failure is the speed of the machine
		Expect(head(nodes[0])).To(BeNumerically("<", closeBlock-30), "the proofs took until the block %d: the window closes at %d", head(nodes[0]), closeBlock)

		// refused at the door of the pool: the proof names the relayer, so another sender is a wrong proof; a byte changed is no point of the curve
		_, err := submit(funded2, nonceOf(addr(funded2)), big.NewInt(0), uint64(gas["register"]), regs[0].data)
		Expect(err).NotTo(BeNil(), "the registration of the relayer sent by another account")
		Expect(err.Error()).To(ContainSubstring("the proof does not verify"))
		forged := append([]byte{}, regs[0].data...)
		forged[len(forged)-1] ^= 1
		_, err = submit(funded, nonceOf(relayer), big.NewInt(0), uint64(gas["register"]), forged)
		Expect(err).NotTo(BeNil(), "a proof with a changed byte")
		Expect(err.Error()).To(ContainSubstring("malformed anonymous operation"))

		nonce := nonceOf(relayer)
		var hashes []common.Hash
		for i, rg := range regs {
			h, err := submit(funded, nonce+uint64(i), big.NewInt(0), uint64(gas["register"]), rg.data)
			Expect(err).To(BeNil(), "registration %d", i)
			hashes = append(hashes, h)
		}
		var last uint64
		for i, h := range hashes {
			r := mined(h, 1)
			Expect(r.leaves()).To(Equal([]common.Hash{common.BytesToHash(regs[i].data[33:65])}), "registration %d appends the leaf the wallet made", i)
			if n := r.BlockNumber.ToInt().Uint64(); n > last {
				last = n
			}
		}
		Expect(last).To(BeNumerically("<", closeBlock), "the registrations are inside the window")
		_, err = submit(funded, nonceOf(relayer), big.NewInt(0), uint64(gas["register"]), regs[0].data)
		Expect(err).NotTo(BeNil(), "the same registration again")
		Expect(err.Error()).To(ContainSubstring("the nullifier is spent"))
		_, err = submit(funded, nonceOf(relayer), big.NewInt(0), uint64(gas["register"]), reused.data)
		Expect(err).NotTo(BeNil(), "a key the chain has seen")
		Expect(err.Error()).To(ContainSubstring("the seal address was registered before"))
		Expect(uint64(stageBOf(nodes[0], hexutil.EncodeUint64(last)).NoteCount)).To(Equal(uint64(totalSeats + len(regs))))

		// ---- the decision at the end of the block 180: five keys of seven seats are enough, no fork
		waitHead(closeBlock+1, 10*time.Minute)
		for _, n := range nodes {
			var rot rotation
			Expect(n.RPC.Call(ctx, &rot, "zbft_getRotation", 1)).To(BeNil())
			Expect(rot).To(Equal(rotation{State: "accepted", Keys: 5, Named: 0}), "%s: the keys came from registrations", n.Name)
		}

		// ---- the term 1 starts at the block 241: its blocks are signed by the registered keys (the fifth is silent: four sign)
		waitHead(termLength+12, 10*time.Minute)
		for number := uint64(termLength - 11); number <= termLength; number++ {
			h, _ := header(nodes[0], number)
			signer, err := types.ECRecover(h)
			Expect(err).To(BeNil())
			Expect(termZero[signer]).To(BeTrue(), "block %d, the last of the term 0, is signed by %s", number, signer.Hex())
		}
		termOne := map[common.Address]bool{}
		for _, k := range next {
			termOne[k.Seal] = true
		}
		for number := uint64(termLength + 1); number <= termLength+12; number++ {
			h, hash := header(nodes[0], number)
			signer, err := types.ECRecover(h)
			Expect(err).To(BeNil())
			Expect(termOne[signer]).To(BeTrue(), "block %d of the term 1 is signed by %s, a key no registration named", number, signer.Hex())
			for _, n := range nodes[1:] {
				_, other := header(n, number)
				Expect(other).To(Equal(hash), "block %d on %s", number, n.Name)
			}
		}

		// ---- a deposit of the second account: half a seat is mined and reverted and takes no coin; a seat makes a note and a live seat
		dep := stageBOf(nodes[0], nil)
		Expect(uint64(dep.Term)).To(Equal(uint64(1)))
		Expect(dep.NewNotesOpen).To(BeTrue())
		liveBefore := uint64(dep.Live)
		depositor := addr(funded2)
		chainT1 := fetch(nodes[3])
		deposit := func(n uint64) []byte {
			out := tl.path("deposit.hex")
			tl.wallet_("deposit", "-chain", chainT1, "-keys", tl.keys, "-origin", depositor.Hex(), "-nonce", fmt.Sprint(n),
				"-note-out", tl.path("deposit-seat.json"), "-out", out)
			return readHex(out)
		}
		depNonce := nonceOf(depositor)
		balBefore := balanceAt(depositor, head(nodes[0]))
		h0, err := submit(funded2, depNonce, big.NewInt(seat/2), uint64(gas["deposit"]), deposit(depNonce))
		Expect(err).To(BeNil())
		bad := mined(h0, 0)
		Expect(bad.leaves()).To(BeEmpty(), "a reverted deposit makes no note")
		bb := bad.BlockNumber.ToInt().Uint64()
		Expect(new(big.Int).Sub(balBefore, balanceAt(depositor, bb))).To(Equal(new(big.Int).Mul(new(big.Int).SetUint64(uint64(bad.GasUsed)), big.NewInt(gasPrice))),
			"the coin of a reverted deposit came back: it cost the gas only")
		Expect(uint64(stageBOf(nodes[0], hexutil.EncodeBig(bad.BlockNumber.ToInt())).Live)).To(Equal(liveBefore))
		depNonce++
		data := deposit(depNonce)
		h1, err := submit(funded2, depNonce, seatBig, uint64(gas["deposit"]), data)
		Expect(err).To(BeNil())
		rec := mined(h1, 1)
		Expect(rec.leaves()).To(Equal([]common.Hash{common.BytesToHash(data[1:33])}))
		Expect(uint64(stageBOf(nodes[0], hexutil.EncodeBig(rec.BlockNumber.ToInt())).Live)).To(Equal(liveBefore + 1))

		// ---- the verdict list of the term 0 closes; keyed seat 3, which never registered, exits with its reward, bonds, and unshields
		for _, n := range nodes {
			n := n
			Eventually(func() uint64 { return uint64(stageBOf(n, nil).JudgedCount) }, 6*time.Minute, 2*time.Second).Should(BeNumerically(">=", 1), n.Name)
		}
		chainJ := fetch(nodes[1])
		exitNote, exitTx := tl.path("value.json"), tl.path("exit.hex")
		tl.wallet_("exit", "-chain", chainJ, "-keys", tl.keys, "-note", seatNote[3], "-relayer", relayer.Hex(), "-note-out", exitNote, "-out", exitTx)
		exitValue := valueOf(exitNote)
		Expect(exitValue.Cmp(new(big.Int).Add(seatBig, fee))).To(Equal(1), "the exit value holds the reward of the seat: above the seat and the fee")
		live := uint64(stageBOf(nodes[0], nil).Live)

		send := func(file string, leaves int, g hexutil.Uint64) *receiptOf {
			h, err := submit(funded, nonceOf(relayer), big.NewInt(0), uint64(g), readHex(file))
			Expect(err).To(BeNil())
			r := mined(h, 1)
			Expect(r.leaves()).To(HaveLen(leaves))
			return r
		}
		exitRec := send(exitTx, 1, gas["exit"])
		Expect(uint64(stageBOf(nodes[0], hexutil.EncodeBig(exitRec.BlockNumber.ToInt())).Live)).To(Equal(live - 1))

		chainE := fetch(nodes[2])
		seat2, change2, bondTx := tl.path("seat2.json"), tl.path("change2.json"), tl.path("bond.hex")
		tl.wallet_("bond", "-chain", chainE, "-keys", tl.keys, "-note", exitNote, "-relayer", relayer.Hex(), "-note-out", seat2, "-change-out", change2, "-out", bondTx)
		bondRec := send(bondTx, 2, gas["bond"])
		Expect(uint64(stageBOf(nodes[0], hexutil.EncodeBig(bondRec.BlockNumber.ToInt())).Live)).To(Equal(live))
		change := valueOf(change2)
		Expect(change).To(Equal(new(big.Int).Sub(exitValue, new(big.Int).Add(seatBig, fee))), "the change of the bond: the value less the seat and the fee")

		amount := new(big.Int).Div(new(big.Int).Sub(change, fee), big.NewInt(2))
		Expect(amount.Sign()).To(Equal(1))
		to := common.HexToAddress("0xfeedfacefeedfacefeedfacefeedfacefeedface")
		Expect(balanceAt(to, head(nodes[0])).Sign()).To(BeZero())
		chainB := fetch(nodes[3])
		rest, unTx := tl.path("rest.json"), tl.path("unshield.hex")
		tl.wallet_("unshield", "-chain", chainB, "-keys", tl.keys, "-note", change2, "-amount", amount.String(), "-to", to.Hex(), "-relayer", relayer.Hex(), "-note-out", rest, "-out", unTx)
		unRec := send(unTx, 1, gas["unshield"])
		ub := unRec.BlockNumber.ToInt().Uint64()
		Expect(balanceAt(to, ub)).To(Equal(amount), "the address got the amount")
		shieldedBefore := stageBOf(nodes[0], hexutil.EncodeUint64(ub-1)).Shielded.ToInt()
		Expect(stageBOf(nodes[0], hexutil.EncodeUint64(ub)).Shielded.ToInt()).To(Equal(new(big.Int).Sub(shieldedBefore, new(big.Int).Add(amount, fee))),
			"the shielded coin went down by the amount and the fee")

		// the spent notes cannot be spent again
		_, err = submit(funded, nonceOf(relayer), big.NewInt(0), uint64(gas["unshield"]), readHex(unTx))
		Expect(err).NotTo(BeNil(), "the unshield again")
		Expect(err.Error()).To(ContainSubstring("the nullifier is spent"))
		_, err = submit(funded, nonceOf(relayer), big.NewInt(0), uint64(gas["exit"]), readHex(exitTx))
		Expect(err).NotTo(BeNil(), "the exit again")
		Expect(err.Error()).To(ContainSubstring("the nullifier is spent"))

		// ---- every node ran every proof: the same chain, the same state root, the same answers of the reader
		at := ub + 3
		waitHead(at, 3*time.Minute)
		h0r, hash0 := header(nodes[0], at)
		ref, err := json.Marshal(stageBOf(nodes[0], hexutil.EncodeUint64(at)))
		Expect(err).To(BeNil())
		for _, n := range nodes[1:] {
			hr, hash := header(n, at)
			Expect(hash).To(Equal(hash0), "the block %d on %s", at, n.Name)
			Expect(hr.Root).To(Equal(h0r.Root), "the state root of the block %d on %s", at, n.Name)
			got, err := json.Marshal(stageBOf(n, hexutil.EncodeUint64(at)))
			Expect(err).To(BeNil())
			Expect(string(got)).To(Equal(string(ref)), "the stage B state at the block %d on %s", at, n.Name)
		}
	})
})

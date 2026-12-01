package functional

import (
	"context"
	"math/big"
	"time"

	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"go-smilo/src/blockchain/regression/src/container"
	ethereum "go-smilo/src/blockchain/smilobft"
	"go-smilo/src/blockchain/smilobft/core/types"
)

const (
	validators = 4
	chainID    = 2017
)

var _ = Describe("TDM-01: Tendermint with the Autonity contract", func() {
	var (
		blockchain container.Blockchain
		key, _     = crypto.GenerateKey()
		sender     = crypto.PubkeyToAddress(key.PublicKey)
		recipient  = common.HexToAddress("0x00000000000000000000000000000000000000aa")
	)

	BeforeEach(func() {
		var err error
		blockchain, err = container.NewTendermintBlockchain(dockerNetwork, validators, sender)
		Expect(err).To(BeNil())
		Expect(blockchain.Start(true)).To(BeNil())
		for _, node := range blockchain.Fullnodes() {
			Expect(node.WaitForBlocks(2, time.Minute)).To(BeNil())
		}
	})

	AfterEach(func() {
		_ = blockchain.Stop(true) // fails for the containers a spec has stopped
		blockchain.Finalize()
	})

	It("TDM-01-01: validators take turns and agree on the blocks", func() {
		nodes := blockchain.Fullnodes()
		Expect(nodes[0].WaitForBlocks(8, time.Minute)).To(BeNil())
		first := nodes[0].NewClient()
		defer first.Close()

		proposers := map[common.Address]bool{}
		for number := int64(1); number <= 8; number++ {
			header, err := first.HeaderByNumber(context.Background(), big.NewInt(number))
			Expect(err).To(BeNil())
			proposers[header.Coinbase] = true
			for _, node := range nodes[1:] {
				Eventually(func() common.Hash {
					client := node.NewClient()
					defer client.Close()
					other, err := client.HeaderByNumber(context.Background(), big.NewInt(number))
					if err != nil {
						return common.Hash{}
					}
					return other.Hash()
				}, 30*time.Second, time.Second).Should(Equal(header.Hash()))
			}
		}
		Expect(len(proposers)).To(BeNumerically(">=", 3))
		for proposer := range proposers {
			Expect([]common.Address{nodes[0].Address(), nodes[1].Address(), nodes[2].Address(), nodes[3].Address()}).To(ContainElement(proposer))
		}
	})

	It("TDM-01-02: processes a transaction on every validator", func() {
		client := blockchain.Fullnodes()[0].NewClient()
		defer client.Close()
		gasPrice := big.NewInt(1000000000)
		tx, err := types.SignTx(types.NewTransaction(0, recipient, big.NewInt(42), 21000, gasPrice, nil), types.NewEIP155Signer(big.NewInt(chainID)), key)
		Expect(err).To(BeNil())
		Expect(client.SendRawTransaction(context.Background(), tx)).To(BeNil())

		for _, node := range blockchain.Fullnodes() {
			node := node
			Eventually(func() int64 {
				c := node.NewClient()
				defer c.Close()
				balance, err := c.BalanceAt(context.Background(), recipient, nil)
				if err != nil {
					return -1
				}
				return balance.Int64()
			}, time.Minute, time.Second).Should(Equal(int64(42)))
		}
	})

	It("TDM-01-03: answers for the contract and the consensus state", func() {
		client, err := blockchain.Fullnodes()[0].DialRPC()
		Expect(err).To(BeNil())
		defer client.Close()

		var committee []interface{}
		Expect(client.Call(&committee, "aut_getCommittee")).To(BeNil())
		Expect(committee).To(HaveLen(validators))

		var members []common.Address
		Expect(client.Call(&members, "aut_getValidators")).To(BeNil())
		for _, node := range blockchain.Fullnodes() {
			Expect(members).To(ContainElement(node.Address()))
		}

		var state struct {
			Height *big.Int
			Client common.Address
		}
		Expect(client.Call(&state, "tendermint_getCoreState")).To(BeNil())
		Expect(state.Client).To(Equal(blockchain.Fullnodes()[0].Address()))
		Expect(state.Height).ToNot(BeNil())
		Expect(state.Height.Sign()).To(Equal(1))
	})

	It("TDM-01-04: needs more than two thirds of the validators", func() {
		nodes := blockchain.Fullnodes()

		Expect(nodes[3].Stop()).To(BeNil())
		Expect(nodes[0].WaitForBlocks(3, 2*time.Minute)).To(BeNil(), "three of four keep going")

		Expect(nodes[2].Stop()).To(BeNil())
		time.Sleep(10 * time.Second) // let a block in flight finish
		Expect(nodes[0].WaitForNoBlocks(0, 30*time.Second)).To(BeNil(), "two of four stop")

		Expect(nodes[2].Start()).To(BeNil())
		Expect(nodes[0].WaitForBlocks(3, 3*time.Minute)).To(BeNil(), "and go on when the third is back")
	})

	// go-smilo failed both with "insufficient balance for transfer" up to v1.9.13.0
	It("TDM-01-05: estimates and calls value sent to a new account", func() {
		client := blockchain.Fullnodes()[1].NewClient()
		defer client.Close()
		nobody := common.HexToAddress("0x00000000000000000000000000000000000000bb")
		msg := ethereum.CallMsg{From: sender, To: &nobody, Value: big.NewInt(1)}
		gas, err := client.EstimateGas(context.Background(), msg)
		Expect(err).To(BeNil())
		Expect(gas).To(Equal(uint64(21000)))
		_, err = client.CallContract(context.Background(), msg, nil)
		Expect(err).To(BeNil())
	})
})

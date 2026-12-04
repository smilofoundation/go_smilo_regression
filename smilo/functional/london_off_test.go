package functional_test

import (
	"context"
	"math/big"

	"github.com/docker/docker/client"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/phayes/freeport"

	"go-smilo/src/blockchain/regression/src/container"
	"go-smilo/src/blockchain/smilobft/core/types"
)

// go-ethereum 1.10.4 has EIP-1559 (the London fork). The code is in go-smilo and the fork is off in every
// network: no header has a base fee, so no block hash changes, and a type 2 transaction is not accepted.
var _ = Describe("SFS-10: London (EIP-1559) is off", func() {
	It("SFS-10-01: no block has a base fee and a dynamic fee transaction is refused", func() {
		dockerClient, err := client.NewEnvClient()
		Expect(err).To(BeNil())

		node := container.NewEthereum(dockerClient,
			container.ImageRepository(container.GetGoSmiloImage()),
			container.ImageTag("latest"),
			container.HostWebSocketPort(freeport.GetPort()),
			container.NetworkPreset("--sport"),
			container.NoDiscover(),
			container.WebSocket(),
			container.WebSocketAddress("0.0.0.0"),
			container.WebSocketAPI("eth,net,web3"),
			container.WebSocketOrigin("*"),
			container.Logging(true),
		)
		Expect(node).NotTo(BeNil())
		defer func() { _ = node.Stop() }()
		Expect(node.Start()).To(BeNil())

		cli := node.NewClient()
		Expect(cli).NotTo(BeNil())
		defer cli.Close()

		// the genesis block and the head
		genesis, err := cli.HeaderByNumber(context.Background(), big.NewInt(0))
		Expect(err).To(BeNil())
		Expect(genesis.BaseFee).To(BeNil(), "the genesis header has a base fee")
		head, err := cli.HeaderByNumber(context.Background(), nil)
		Expect(err).To(BeNil())
		Expect(head.BaseFee).To(BeNil(), "the head has a base fee")

		// a transaction of type 2, signed for the chain, is turned away: the signer of the node, with London
		// and Berlin off, cannot tell its sender (the message is "invalid sender"; the other is for a node
		// which knows the type but not the fork)
		key, err := crypto.GenerateKey()
		Expect(err).To(BeNil())
		chainID := big.NewInt(20080914)
		to := common.HexToAddress("0xaa")
		tx, err := types.SignNewTx(key, types.NewLondonSigner(chainID), &types.DynamicFeeTx{
			ChainID:   chainID,
			Nonce:     0,
			GasTipCap: big.NewInt(1),
			GasFeeCap: big.NewInt(2),
			Gas:       21000,
			To:        &to,
			Value:     big.NewInt(1),
		})
		Expect(err).To(BeNil())
		err = cli.SendRawTransaction(context.Background(), tx)
		Expect(err).NotTo(BeNil())
		Expect(err.Error()).To(MatchRegexp("invalid sender|transaction type not supported"))
	})
})

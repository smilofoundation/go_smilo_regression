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

// go-ethereum 1.9.16 caps the fee of a transaction sent through the node, 1 coin by default.
var _ = Describe("SFS-09: Limits of the RPC", func() {
	It("SFS-09-01: a transaction whose fee is above the cap is refused", func() {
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

		key, err := crypto.GenerateKey()
		Expect(err).To(BeNil())
		signer := types.NewEIP155Signer(big.NewInt(20080914))
		send := func(gasPrice int64) error {
			tx, err := types.SignTx(types.NewTransaction(0, common.HexToAddress("0xaa"), big.NewInt(1), 21000, big.NewInt(gasPrice), nil), signer, key)
			Expect(err).To(BeNil())
			return cli.SendRawTransaction(context.Background(), tx)
		}

		// 21000 gas at 1e14 is 2.1 coins
		err = send(100000000000000)
		Expect(err).NotTo(BeNil())
		Expect(err.Error()).To(ContainSubstring("exceeds the configured cap"))

		// a cheap one is turned away for another reason: the sender has nothing
		err = send(1000000000)
		Expect(err).NotTo(BeNil())
		Expect(err.Error()).NotTo(ContainSubstring("exceeds the configured cap"))
	})
})

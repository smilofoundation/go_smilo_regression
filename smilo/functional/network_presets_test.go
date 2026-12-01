// Copyright 2020 smilofoundation/regression Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package functional_test

import (
	"context"
	"math/big"

	"github.com/docker/docker/client"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/ginkgo/extensions/table"
	. "github.com/onsi/gomega"
	"github.com/phayes/freeport"

	"go-smilo/src/blockchain/regression/src/container"
)

// --sport and --testnet did not start in any release from v1.9.7.0 to v1.9.13.0.
var _ = Describe("SFS-00: Network flags", func() {
	DescribeTable("SFS-00-01: a node started with a network flag is on that network",
		func(flag string, networkID int64, genesis string) {
			dockerClient, err := client.NewEnvClient()
			Expect(err).To(BeNil())

			node := container.NewEthereum(dockerClient,
				container.ImageRepository(container.GetGoSmiloImage()),
				container.ImageTag("latest"),
				container.HostWebSocketPort(freeport.GetPort()),
				container.NetworkPreset(flag),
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
			id, err := cli.NetworkID(context.Background())
			Expect(err).To(BeNil())
			Expect(id.Int64()).To(Equal(networkID))
			header, err := cli.HeaderByNumber(context.Background(), big.NewInt(0))
			Expect(err).To(BeNil())
			Expect(header.Hash().Hex()).To(Equal(genesis))
		},
		Entry("--sport", "--sport", int64(20080914), "0xe6ff29360c8524bfc8a07a07f1804bc6a81643a3d00e9320686de4055f713c3b"),
		Entry("--testnet", "--testnet", int64(10), "0x853e0fbdc73a57c3f74b5716ce778fe0dd45025d00c3f016b9cc33bac7b0d92e"),
	)
})

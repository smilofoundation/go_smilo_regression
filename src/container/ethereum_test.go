// Copyright 2020 smilofoundation/regression Authors
// Copyright 2019 smilofoundation/regression Authors
// Copyright 2017 AMIS Technologies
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

package container

import (
	"fmt"
	"net"
	"testing"

	"github.com/docker/docker/client"
	"github.com/phayes/freeport"
)

func TestEthereumContainer(t *testing.T) {

	dockerClient, err := client.NewEnvClient()
	if err != nil {
		t.Error(err)
	}

	geth := NewEthereum(
		dockerClient,
		ImageRepository(GetGoSmiloImage()),
		ImageTag("latest"),
		DataDir("/data"),
		WebSocket(),
		WebSocketAddress("0.0.0.0"),
		WebSocketAPI("admin,eth,net,web3,personal"),
		HostWebSocketPort(freeport.GetPort()),
		WebSocketOrigin("*"),
		NoDiscover(),
	)

	err = geth.Start()
	if err != nil {
		t.Error(err)
	}

	if !geth.Running() {
		t.Error("geth should be running")
	}

	err = geth.Stop()
	if err != nil {
		t.Error(err)
	}
}

// A host port which is taken between the moment it is chosen and the bind of docker must not fail the
// start of the node: the harness takes another port (it failed specs with "port is already allocated").
func TestStartTakesAnotherPortWhenTheHostPortIsTaken(t *testing.T) {
	dockerClient, err := client.NewEnvClient()
	if err != nil {
		t.Fatal(err)
	}

	// the port is held by a socket of the host while the node starts
	l, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	taken := l.Addr().(*net.TCPAddr).Port

	geth := NewEthereum(
		dockerClient,
		ImageRepository(GetGoSmiloImage()),
		ImageTag("latest"),
		DataDir("/data"),
		WebSocket(),
		WebSocketAddress("0.0.0.0"),
		WebSocketAPI("admin,eth,net,web3,personal"),
		HostWebSocketPort(taken),
		WebSocketOrigin("*"),
		NoDiscover(),
	)

	if err := geth.Start(); err != nil {
		t.Fatalf("the node did not start on another port: %v", err)
	}
	defer geth.Stop()

	if geth.wsPort == fmt.Sprintf("%d", taken) {
		t.Fatalf("the node still publishes the taken port %d", taken)
	}
	if !geth.Running() {
		t.Error("geth should be running")
	}
}

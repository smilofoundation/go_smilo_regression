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
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
)

const (
	FirstOctet  = 172
	SecondOctet = 17

	lastPrivateSecondOctet = 31
	fallbackSecondOctet    = 200
	networkNamePrefix      = "testnet"
)

type NetworkManager interface {
	TryGetFreeSubnet() string
}

var defaultNetworkManager = newNetworkManager()

func newNetworkManager() *networkManager {
	return &networkManager{
		secondOctet: SecondOctet,
	}
}

type networkManager struct {
	mutex       sync.Mutex
	secondOctet int
}

func (n *networkManager) TryGetFreeSubnet() string {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	n.secondOctet++
	// Only private ranges. A node treats an address outside them as one of the internet and takes one inbound connection of it
	// in 30 seconds, and the containers can all reach each other through one address (the gateway): the nodes then do not peer.
	// 172.16/12 ends at 172.31, which a machine with many docker networks fills: go on in 10/8.
	if n.secondOctet <= lastPrivateSecondOctet {
		return fmt.Sprintf("%d.%d.0.0/16", FirstOctet, n.secondOctet)
	}
	return fmt.Sprintf("10.%d.0.0/16", fallbackSecondOctet+(n.secondOctet-lastPrivateSecondOctet-1)%(256-fallbackSecondOctet))
}

type DockerNetwork struct {
	client  *client.Client
	id      string
	name    string
	ipv4Net *net.IPNet

	mutex   sync.Mutex
	ipIndex net.IP
}

func NewDockerNetwork() (*DockerNetwork, error) {
	c, err := client.NewEnvClient()
	if err != nil {
		return nil, err
	}

	network := &DockerNetwork{
		client: c,
	}

	if err := network.create(); err != nil {
		return nil, err
	}

	return network, nil
}

// create creates a user-defined docker network
func (n *DockerNetwork) create() error {
	n.name = fmt.Sprintf("%s%d", networkNamePrefix, time.Now().Unix())

	var maxTryCount = 64
	var err error
	var cResp types.NetworkCreateResponse
	var subnet string
	for i := 0; i < maxTryCount && n.id == ""; i++ {
		subnet = defaultNetworkManager.TryGetFreeSubnet()
		ipam := &network.IPAM{
			Config: []network.IPAMConfig{
				{
					Subnet: subnet,
				},
			},
		}
		cResp, err = n.client.NetworkCreate(context.Background(), n.name, types.NetworkCreate{
			IPAM: ipam,
		})
		if err == nil {
			break
		}
	}

	if err != nil {
		return err
	}
	n.id = cResp.ID
	_, n.ipv4Net, err = net.ParseCIDR(subnet)
	if err != nil {
		return err
	}
	// IP starts with xxx.xxx.0.1
	// Because xxx.xxx.0.1 is reserved for default Gateway IP
	n.ipIndex = net.IPv4(n.ipv4Net.IP[0], n.ipv4Net.IP[1], 0, 1)
	return nil
}

func (n *DockerNetwork) ID() string {
	return n.id
}

func (n *DockerNetwork) Name() string {
	return n.name
}

func (n *DockerNetwork) Subnet() string {
	return n.ipv4Net.String()
}

func (n *DockerNetwork) Remove() error {
	return n.client.NetworkRemove(context.Background(), n.id)
}

func (n *DockerNetwork) GetFreeIPAddrs(num int) ([]net.IP, error) {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	ips := make([]net.IP, 0)
	for len(ips) < num && n.ipv4Net.Contains(n.ipIndex) {
		ip := dupIP(n.ipIndex)
		for j := len(ip) - 1; j >= 0; j-- {
			ip[j]++
			if ip[j] > 0 {
				break
			}
		}
		n.ipIndex = ip
		ips = append(ips, ip)
	}

	if len(ips) != num {
		return nil, errors.New("insufficient IP address.")
	}
	return ips, nil
}

func dupIP(ip net.IP) net.IP {
	// To save space, try and only use 4 bytes
	if x := ip.To4(); x != nil {
		ip = x
	}
	dup := make(net.IP, len(ip))
	copy(dup, ip)
	return dup
}

// Package dockernodes starts the two kinds of node of the interop specs in docker: a go-ethereum node of upstream and
// a go-smilo node, on one genesis and one JWT secret, and peers them.
package dockernodes

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	docker "github.com/docker/docker/client"
	"github.com/docker/go-connections/nat"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/log"
	"github.com/phayes/freeport"

	"go-smilo/src/blockchain/regression/src/interop"
	"go-smilo/src/blockchain/smilobft/crypto/autcrypto"
	"go-smilo/src/blockchain/smilobft/crypto/blst"
)

// The upstream node of the specs.
const (
	UpstreamImage = "ethereum/client-go"
	UpstreamTag   = "v1.17.11"
)

// Test keys of the funded accounts of the genesis (no value outside of the specs).
const (
	FundedKey  = "b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291" // 0x71562b71999873db5b286df957af199ec94617f7
	FundedKey2 = "49a7b37aa6f6645917e7b807e9d1c00d4fa71f18343b0d4122a4d2df64dd6fee" // 0x0d3ab14bbad3d99f4203bd7a11acb94882050e7e
	ChainID    = 7771
)

const p2pPort = 30303

// Dir is the host directory the nodes of a spec share: the genesis and the JWT secret. Each node has its data under it.
type Dir struct{ Path string }

// NewDir makes the directory with the genesis and a new JWT secret.
func NewDir() (*Dir, error) {
	path, err := os.MkdirTemp("", "interop")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o777); err != nil {
		return nil, err
	}
	secret := make([]byte, 32)
	if _, err := io.ReadFull(randReader{}, secret); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(path, "jwt.hex"), []byte(hex.EncodeToString(secret)), 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(path, "genesis.json"), interop.GenesisJSON, 0o644); err != nil {
		return nil, err
	}
	return &Dir{Path: path}, nil
}

// Remove deletes the directory.
func (d *Dir) Remove() { _ = os.RemoveAll(d.Path) }

func (d *Dir) secret() (string, error) {
	data, err := os.ReadFile(filepath.Join(d.Path, "jwt.hex"))
	return string(data), err
}

// Spec says which node to start.
type Spec struct {
	Name     string // the name of the container, and of its data directory
	Image    string
	Tag      string
	Network  string // the docker network the nodes share
	SyncMode string // "full" (the default) or "snap"

	// What a validator of a chain with its own engine needs (all optional).
	Genesis string // the file of the genesis in the shared directory, "genesis.json" by default
	NodeKey string // the hex of the node key: the validators of a BFT chain sign with it
	// BLSKey is the BLS key of the validator, for a chain with "bls-keys" (chainedhotstuff, jolteon, fasthotstuff): a node started with --nodekey reads it
	// from the file autonitykeys of its data directory, where this is written before the start. It needs NodeKey.
	BLSKey blst.SecretKey
	Mine   bool     // start with --mine
	APIs   string   // more RPC modules for the HTTP endpoint (next to eth,net,web3,admin,txpool,debug)
	Args   []string // more arguments of geth, as they are (a file of the shared directory is /work/<name>)

	// A limit for a measurement of many nodes on one host (optional).
	CPUs float64  // the cores the container may use (docker NanoCPUs), 0 for no limit
	Env  []string // environment variables of the node ("GOMAXPROCS=2")
}

// Node is a node which runs in docker.
type Node struct {
	Name   string
	IP     string // the address on the docker network
	RPC    *interop.RPC
	Engine *interop.RPC

	cli *docker.Client
	id  string
}

func genesisFile(spec Spec) string {
	if spec.Genesis != "" {
		return spec.Genesis
	}
	return "genesis.json"
}

// WriteFile puts a file (another genesis) into the shared directory.
func (d *Dir) WriteFile(name string, data []byte) error {
	return os.WriteFile(filepath.Join(d.Path, name), data, 0o644)
}

func ensureImage(ctx context.Context, cli *docker.Client, image string) error {
	f := filters.NewArgs()
	f.Add("reference", image)
	images, err := cli.ImageList(ctx, types.ImageListOptions{Filters: f})
	if err == nil && len(images) > 0 {
		return nil
	}
	out, err := cli.ImagePull(ctx, image, types.ImagePullOptions{})
	if err != nil {
		return fmt.Errorf("pull %s: %w", image, err)
	}
	defer out.Close()
	_, err = io.Copy(io.Discard, out)
	return err
}

// Start initialises the data directory with the genesis, starts the node and waits until its RPC answers.
func Start(ctx context.Context, cli *docker.Client, dir *Dir, spec Spec) (*Node, error) {
	image := spec.Image + ":" + spec.Tag
	if err := ensureImage(ctx, cli, image); err != nil {
		return nil, err
	}
	data := filepath.Join(dir.Path, spec.Name)
	if err := os.MkdirAll(data, 0o777); err != nil {
		return nil, err
	}
	if err := os.Chmod(data, 0o777); err != nil {
		return nil, err
	}
	user := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	binds := []string{dir.Path + ":/work", data + ":/data"}

	// init: write the genesis block
	created, err := cli.ContainerCreate(ctx, &container.Config{
		Image: image, User: user, Cmd: []string{"--datadir", "/data", "init", "/work/" + genesisFile(spec)},
	}, &container.HostConfig{Binds: binds}, nil, "")
	if err != nil {
		return nil, err
	}
	if err := cli.ContainerStart(ctx, created.ID, types.ContainerStartOptions{}); err != nil {
		return nil, err
	}
	waitC, errC := cli.ContainerWait(ctx, created.ID, container.WaitConditionNotRunning)
	select {
	case status := <-waitC:
		if status.StatusCode != 0 {
			logs := containerLogs(ctx, cli, created.ID)
			_ = cli.ContainerRemove(ctx, created.ID, types.ContainerRemoveOptions{Force: true})
			return nil, fmt.Errorf("init of %s ended with %d: %s", spec.Name, status.StatusCode, logs)
		}
	case err := <-errC:
		return nil, err
	case <-time.After(2 * time.Minute):
		return nil, fmt.Errorf("init of %s did not end", spec.Name)
	}
	_ = cli.ContainerRemove(ctx, created.ID, types.ContainerRemoveOptions{Force: true})

	sync := spec.SyncMode
	if sync == "" {
		sync = "full"
	}
	apis := "eth,net,web3,admin,txpool,debug"
	if spec.APIs != "" {
		apis += "," + spec.APIs
	}
	exposed := nat.PortSet{"8545/tcp": {}, "8551/tcp": {}}
	cmd := []string{
		"--datadir", "/data", "--networkid", fmt.Sprint(ChainID), "--nodiscover", "--syncmode", sync, "--verbosity", "3",
		"--port", fmt.Sprint(p2pPort),
		"--http", "--http.addr", "0.0.0.0", "--http.port", "8545", "--http.api", apis,
		"--http.vhosts", "*", "--http.corsdomain", "*",
		"--authrpc.addr", "0.0.0.0", "--authrpc.port", "8551", "--authrpc.vhosts", "*", "--authrpc.jwtsecret", "/work/jwt.hex",
	}
	if spec.NodeKey != "" {
		if err := os.WriteFile(filepath.Join(data, "nodekey"), []byte(spec.NodeKey), 0o644); err != nil {
			return nil, err
		}
		cmd = append(cmd, "--nodekey", "/data/nodekey")
		if spec.BLSKey != nil {
			nodeKey, err := crypto.HexToECDSA(spec.NodeKey)
			if err != nil {
				return nil, err
			}
			if err := os.MkdirAll(filepath.Join(data, "geth"), 0o777); err != nil {
				return nil, err
			}
			if err := autcrypto.SaveAutonityKeys(filepath.Join(data, "geth", "autonitykeys"), nodeKey, spec.BLSKey); err != nil {
				return nil, err
			}
		}
	}
	if spec.Mine {
		cmd = append(cmd, "--mine", "--miner.threads", "1")
	}
	cmd = append(cmd, spec.Args...)
	// The host ports are taken by the harness before docker binds them: another container or a socket of the host can take one in
	// between ("Bind for 127.0.0.1:41591 failed: port is already allocated"). That is not a failure of the node: the container is
	// removed, other ports are taken and the start is tried again, as container.Start does for the other specs.
	var (
		resp               container.ContainerCreateCreatedBody
		node               *Node
		httpPort, authPort int
	)
	for attempt := 1; ; attempt++ {
		httpPort, authPort = freeport.GetPort(), freeport.GetPort()
		bindings := nat.PortMap{
			"8545/tcp": {{HostIP: "127.0.0.1", HostPort: fmt.Sprint(httpPort)}},
			"8551/tcp": {{HostIP: "127.0.0.1", HostPort: fmt.Sprint(authPort)}},
		}
		resp, err = cli.ContainerCreate(ctx, &container.Config{
			Hostname: spec.Name, Image: image, User: user, Cmd: cmd, ExposedPorts: exposed, Env: spec.Env,
		}, &container.HostConfig{Binds: binds, PortBindings: bindings, Resources: container.Resources{NanoCPUs: int64(spec.CPUs * 1e9)}},
			&network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{spec.Network: {}}}, "")
		if err != nil {
			return nil, err
		}
		node = &Node{Name: spec.Name, cli: cli, id: resp.ID}
		err = cli.ContainerStart(ctx, resp.ID, types.ContainerStartOptions{})
		if err == nil {
			break
		}
		_ = node.Stop(ctx)
		if !isPortCollision(err) || attempt >= maxStartAttempts {
			return nil, err
		}
		log.Warn("A host port was taken before docker could bind it, starting again", "node", spec.Name, "attempt", attempt, "err", err)
	}
	secret, err := dir.secret()
	if err != nil {
		_ = node.Stop(ctx)
		return nil, err
	}
	if node.RPC, err = interop.NewRPC(fmt.Sprintf("http://127.0.0.1:%d", httpPort), ""); err != nil {
		_ = node.Stop(ctx)
		return nil, err
	}
	if node.Engine, err = interop.NewRPC(fmt.Sprintf("http://127.0.0.1:%d", authPort), secret); err != nil {
		_ = node.Stop(ctx)
		return nil, err
	}
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		if _, err := node.RPC.HeadNumber(ctx); err == nil {
			break
		}
		if time.Now().After(deadline) {
			logs := node.Logs(ctx)
			_ = node.Stop(ctx)
			return nil, fmt.Errorf("%s did not answer its RPC: %s", spec.Name, logs)
		}
	}
	info, err := cli.ContainerInspect(ctx, resp.ID)
	if err != nil {
		_ = node.Stop(ctx)
		return nil, err
	}
	if n := info.NetworkSettings.Networks[spec.Network]; n != nil {
		node.IP = n.IPAddress
	}
	return node, nil
}

// UseDirectRPC makes the RPC client of the node call the address of the container on its docker network (the host reaches the bridge
// directly) and not the port which docker forwards to 127.0.0.1, so that a measurement of many nodes does not go through docker's port proxy.
func (n *Node) UseDirectRPC() error {
	if n.IP == "" {
		return fmt.Errorf("%s has no address on its network", n.Name)
	}
	r, err := interop.NewRPC(fmt.Sprintf("http://%s:8545", n.IP), "")
	if err != nil {
		return err
	}
	n.RPC = r
	return nil
}

// maxStartAttempts is how many times a node is started when docker cannot bind a host port.
const maxStartAttempts = 5

// isPortCollision tells that docker could not publish a port because the host uses it.
func isPortCollision(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "port is already allocated") || strings.Contains(msg, "address already in use")
}

func containerLogs(ctx context.Context, cli *docker.Client, id string) string {
	out, err := cli.ContainerLogs(ctx, id, types.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "60"})
	if err != nil {
		return err.Error()
	}
	defer out.Close()
	data, _ := io.ReadAll(out)
	return string(data)
}

// ID is the id of the container of the node, and Client the docker client which started it: a spec which shapes the network of a node
// (another container which shares its network namespace) or reads its statistics needs them.
func (n *Node) ID() string { return n.id }

// Client is the docker client of the node.
func (n *Node) Client() *docker.Client { return n.cli }

// Logs returns the last lines of the log of the node.
func (n *Node) Logs(ctx context.Context) string { return containerLogs(ctx, n.cli, n.id) }

// Stop stops and removes the node.
func (n *Node) Stop(ctx context.Context) error {
	timeout := 20 * time.Second
	_ = n.cli.ContainerStop(ctx, n.id, &timeout)
	return n.cli.ContainerRemove(ctx, n.id, types.ContainerRemoveOptions{Force: true})
}

// Peer is what a node says of a connected peer.
type Peer struct {
	Name      string
	Caps      []string
	Protocols []string
}

// Peers returns the peers of the node.
func (n *Node) Peers(ctx context.Context) ([]Peer, error) {
	var raw []struct {
		Name      string                     `json:"name"`
		Caps      []string                   `json:"caps"`
		Protocols map[string]json.RawMessage `json:"protocols"`
	}
	if err := n.RPC.Call(ctx, &raw, "admin_peers"); err != nil {
		return nil, err
	}
	peers := make([]Peer, len(raw))
	for i, p := range raw {
		peers[i] = Peer{Name: p.Name, Caps: p.Caps}
		for name := range p.Protocols {
			peers[i].Protocols = append(peers[i].Protocols, name)
		}
	}
	return peers, nil
}

// AddPeer makes the node dial the other one, on the docker network.
func (n *Node) AddPeer(ctx context.Context, other *Node) error {
	url, err := other.EnodeURL(ctx)
	if err != nil {
		return err
	}
	return n.AddPeerURL(ctx, url)
}

// EnodeURL is the enode URL of the node as the other nodes of its docker network reach it.
func (n *Node) EnodeURL(ctx context.Context) (string, error) {
	var info struct {
		Enode string `json:"enode"`
	}
	if err := n.RPC.Call(ctx, &info, "admin_nodeInfo"); err != nil {
		return "", err
	}
	pub := strings.SplitN(info.Enode, "@", 2)[0]
	return fmt.Sprintf("%s@%s:%d", pub, n.IP, p2pPort), nil
}

// AddPeerURL asks the node to dial (and keep dialing) an enode.
func (n *Node) AddPeerURL(ctx context.Context, url string) error {
	return n.RPC.Call(ctx, nil, "admin_addPeer", url)
}

// WaitPeers waits until the node has the number of peers.
func (n *Node) WaitPeers(ctx context.Context, count int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if peers, err := n.Peers(ctx); err == nil && len(peers) >= count {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s has not %d peers after %v", n.Name, count, timeout)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

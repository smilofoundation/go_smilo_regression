package container

import (
	"fmt"
	"net"
	"strings"
	"sync"

	"github.com/phayes/freeport"
)

// handedOut are the host ports this process has chosen for its containers. The operating system
// may hand a port out again as soon as it is released, and a port is only taken when docker binds
// it, much later than the moment it is chosen.
var handedOut = struct {
	sync.Mutex
	ports map[int]struct{}
}{ports: make(map[int]struct{})}

// freeHostPort returns a host port to publish a container port on: one that this process has not
// chosen before and that can be bound on all interfaces right now (docker binds 0.0.0.0).
func freeHostPort() int {
	for i := 0; i < 100; i++ {
		port := freeport.GetPort()

		handedOut.Lock()
		_, taken := handedOut.ports[port]
		if !taken && canBind(port) {
			handedOut.ports[port] = struct{}{}
			handedOut.Unlock()
			return port
		}
		handedOut.Unlock()
	}
	// No better answer: the retry of the container start takes another port if this one is taken.
	return freeport.GetPort()
}

// canBind reports whether nothing on the host uses the port.
func canBind(port int) bool {
	l, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", port))
	if err != nil {
		return false
	}
	l.Close()
	return true
}

// isPortCollision reports whether docker could not publish a port because the host uses it:
// "Bind for 0.0.0.0:45399 failed: port is already allocated" (the port of another container or
// of a socket of the host), or "address already in use" (the docker proxy could not bind).
func isPortCollision(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "port is already allocated") || strings.Contains(msg, "address already in use")
}

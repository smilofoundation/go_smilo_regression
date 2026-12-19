package container

import (
	"net"
	"testing"
)

// Every subnet the harness tries is a private one, also after the ones of 172.16/12 are used up.
func TestSubnetsArePrivate(t *testing.T) {
	m := newNetworkManager()
	seen := map[string]bool{}
	for i := 0; i < 64; i++ {
		subnet := m.TryGetFreeSubnet()
		ip, _, err := net.ParseCIDR(subnet)
		if err != nil {
			t.Fatalf("try %d: %v", i, err)
		}
		private := ip.To4()[0] == 10 || ip.To4()[0] == 172 && ip.To4()[1] >= 16 && ip.To4()[1] <= 31
		if !private {
			t.Fatalf("try %d: %s is not a private range", i, subnet)
		}
		if seen[subnet] {
			t.Fatalf("try %d: %s again", i, subnet)
		}
		seen[subnet] = true
	}
}

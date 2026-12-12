package dockernodes

import (
	"errors"
	"fmt"
	"testing"
)

// The errors of docker which mean that a host port was taken between the moment it was chosen and the bind are told from the others.
func TestIsPortCollision(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{errors.New("Error response from daemon: failed to set up container networking: driver failed programming external connectivity on endpoint x (abc): Bind for 127.0.0.1:41591 failed: port is already allocated"), true},
		{errors.New("listen tcp 127.0.0.1:8545: bind: address already in use"), true},
		{fmt.Errorf("wrapped: %w", errors.New("port is already allocated")), true},
		{errors.New("no such image"), false},
		{nil, false},
	} {
		if got := isPortCollision(tc.err); got != tc.want {
			t.Errorf("%v: %v", tc.err, got)
		}
	}
}

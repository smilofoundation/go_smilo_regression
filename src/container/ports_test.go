package container

import (
	"errors"
	"fmt"
	"net"
	"testing"
)

func TestIsPortCollision(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("some other error"), false},
		{errors.New("Error response from daemon: driver failed programming external connectivity on endpoint x (abc): Bind for 0.0.0.0:45399 failed: port is already allocated"), true},
		{errors.New("listen tcp4 0.0.0.0:35967: bind: address already in use"), true},
		{fmt.Errorf("wrapped: %w", errors.New("port is already allocated")), true},
	} {
		if got := isPortCollision(tt.err); got != tt.want {
			t.Errorf("isPortCollision(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

func TestFreeHostPortIsNotHandedOutTwiceAndCanBeBound(t *testing.T) {
	seen := make(map[int]struct{})
	for i := 0; i < 200; i++ {
		port := freeHostPort()
		if _, ok := seen[port]; ok {
			t.Fatalf("port %d was handed out twice", port)
		}
		seen[port] = struct{}{}
		if !canBind(port) {
			t.Fatalf("port %d cannot be bound", port)
		}
	}
}

func TestFreeHostPortSkipsAPortOfTheHost(t *testing.T) {
	l, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	used := l.Addr().(*net.TCPAddr).Port
	if canBind(used) {
		t.Fatalf("port %d is in use and canBind says it is free", used)
	}
	for i := 0; i < 200; i++ {
		if port := freeHostPort(); port == used {
			t.Fatalf("freeHostPort returned the port %d which a listener holds", port)
		}
	}
}

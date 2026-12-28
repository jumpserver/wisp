package forward

import (
	"errors"
	"net"
	"testing"
)

func TestSSHForwardBindsLoopbackByDefault(t *testing.T) {
	assertBindHost(t, "", true)
}

func TestSSHForwardAllowsExplicitExternalBind(t *testing.T) {
	assertBindHost(t, "0.0.0.0", false)
}

func TestSSHForwardNilSafeAndIdempotentStop(t *testing.T) {
	var unstarted SSHForward
	if addr := unstarted.GetTCPAddr(); addr != nil {
		t.Fatalf("GetTCPAddr() before Start = %v, want nil", addr)
	}
	unstarted.Stop()
	unstarted.Stop()
	if err := unstarted.Start(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Start() after Stop error = %v, want net.ErrClosed", err)
	}

	fwd := &SSHForward{BindHost: "127.0.0.1", DstAddr: "127.0.0.1:22"}
	if err := fwd.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := fwd.Start(); !errors.Is(err, ErrAlreadyStarted) {
		t.Fatalf("second Start() error = %v, want ErrAlreadyStarted", err)
	}
	addr := fwd.GetTCPAddr()
	if addr == nil {
		t.Fatalf("GetTCPAddr() after Start = nil")
	}
	conn, err := net.Dial("tcp", addr.String())
	if err != nil {
		t.Fatalf("Dial() error = %v", err)
	}
	// With nil Client, forward() must close the accepted conn cleanly without panicking.
	buf := make([]byte, 1)
	if _, readErr := conn.Read(buf); readErr == nil {
		t.Fatalf("expected closed connection when Client is nil")
	}
	_ = conn.Close()

	fwd.Stop()
	fwd.Stop()
}

func assertBindHost(t *testing.T, bindHost string, wantLoopback bool) {
	t.Helper()
	forward := &SSHForward{BindHost: bindHost}
	if err := forward.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(forward.Stop)

	addr := forward.GetTCPAddr()
	if got := addr.IP.IsLoopback(); got != wantLoopback {
		t.Fatalf("Start() bound %s, loopback = %v, want %v", addr, got, wantLoopback)
	}
}

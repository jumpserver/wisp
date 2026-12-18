package forward

import "testing"

func TestSSHForwardBindsLoopbackByDefault(t *testing.T) {
	assertBindHost(t, "", true)
}

func TestSSHForwardAllowsExplicitExternalBind(t *testing.T) {
	assertBindHost(t, "0.0.0.0", false)
}

func assertBindHost(t *testing.T, bindHost string, wantLoopback bool) {
	t.Helper()
	forward := &SSHForward{BindHost: bindHost}
	if err := forward.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() {
		if forward.ln != nil {
			_ = forward.ln.Close()
		}
	})

	addr := forward.GetTCPAddr()
	if got := addr.IP.IsLoopback(); got != wantLoopback {
		t.Fatalf("Start() bound %s, loopback = %v, want %v", addr, got, wantLoopback)
	}
}

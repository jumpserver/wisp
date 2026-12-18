package config

import "testing"

func TestDefaultForwardBindHost(t *testing.T) {
	if got := getDefaultConfig().ForwardBindHost; got != "127.0.0.1" {
		t.Fatalf("getDefaultConfig().ForwardBindHost = %q, want %q", got, "127.0.0.1")
	}
}

func TestForwardBindHostFromEnvironment(t *testing.T) {
	t.Setenv("FORWARD_BIND_HOST", "0.0.0.0")
	conf := getDefaultConfig()

	loadConfigFromEnv(&conf)

	if conf.ForwardBindHost != "0.0.0.0" {
		t.Fatalf("loadConfigFromEnv() ForwardBindHost = %q, want %q", conf.ForwardBindHost, "0.0.0.0")
	}
}

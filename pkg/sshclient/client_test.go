package sshclient

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestDefaultKeyboardInteractiveAnswersAllQuestions(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("create host signer: %v", err)
	}

	const wantPass = "secret-password"
	serverCfg := &ssh.ServerConfig{
		KeyboardInteractiveCallback: func(conn ssh.ConnMetadata, client ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
			answers, challengeErr := client(
				conn.User(),
				"multi-prompt auth",
				[]string{"Prompt 1:", "Prompt 2:"},
				[]bool{false, false},
			)
			if challengeErr != nil {
				return nil, challengeErr
			}
			if len(answers) != 2 || answers[0] != wantPass || answers[1] != wantPass {
				return nil, errors.New("unexpected keyboard-interactive answers")
			}
			return &ssh.Permissions{}, nil
		},
	}
	serverCfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		sshConn, chans, reqs, handshakeErr := ssh.NewServerConn(conn, serverCfg)
		if handshakeErr != nil {
			return
		}
		defer sshConn.Close()
		go ssh.DiscardRequests(reqs)
		for ch := range chans {
			_ = ch.Reject(ssh.Prohibited, "test server")
		}
	}()

	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}
	client, err := NewWithCfg(&Config{
		Host:     host,
		Port:     port,
		Username: "tester",
		Password: wantPass,
		Timeout:  5,
	})
	if err != nil {
		t.Fatalf("NewWithCfg() error = %v", err)
	}
	_ = client.Close()
	<-serverDone
}

func TestAuthMethodsDoesNotMutateConfig(t *testing.T) {
	cfg := &Config{Password: "pw"}
	methods := cfg.AuthMethods()
	if len(methods) != 2 {
		t.Fatalf("len(AuthMethods()) = %d, want 2", len(methods))
	}
	if cfg.keyboardAuth != nil {
		t.Fatalf("AuthMethods() mutated cfg.keyboardAuth")
	}
}

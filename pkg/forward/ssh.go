package forward

import (
	"errors"
	"io"
	"net"
	"sync"

	"golang.org/x/crypto/ssh"

	"github.com/jumpserver/wisp/pkg/logger"
)

type SSHForward struct {
	Client   *ssh.Client
	DstAddr  string
	BindHost string

	mu     sync.Mutex
	ln     net.Listener
	addr   *net.TCPAddr
	closed bool
}

var ErrAlreadyStarted = errors.New("ssh forward already started")

func (s *SSHForward) Start() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return net.ErrClosed
	}
	if s.ln != nil {
		s.mu.Unlock()
		return ErrAlreadyStarted
	}
	bindHost := s.BindHost
	s.mu.Unlock()

	if bindHost == "" {
		bindHost = "127.0.0.1"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(bindHost, "0"))
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return net.ErrClosed
	}
	if s.ln != nil {
		s.mu.Unlock()
		_ = ln.Close()
		return ErrAlreadyStarted
	}
	s.ln = ln
	s.mu.Unlock()
	go s.run(ln)
	return nil
}

func (s *SSHForward) GetTCPAddr() *net.TCPAddr {
	s.mu.Lock()
	ln := s.ln
	s.mu.Unlock()
	if ln == nil {
		return nil
	}
	addr, _ := ln.Addr().(*net.TCPAddr)
	return addr
}

func (s *SSHForward) Stop() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	ln := s.ln
	client := s.Client
	s.mu.Unlock()

	if ln != nil {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			logger.Error(err)
		}
	}
	if client != nil {
		if err := client.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			logger.Error(err)
		}
	}
}

func (s *SSHForward) String() string {
	return s.DstAddr
}

func (s *SSHForward) run(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				logger.Errorf("listen %s accept failed: %v", ln.Addr(), err)
			}
			return
		}
		go s.forward(conn)
	}
}

func (s *SSHForward) forward(conn net.Conn) {
	defer conn.Close()
	if s.Client == nil {
		logger.Errorf("ssh.Dial %s failed: nil ssh client\n", s.DstAddr)
		return
	}
	proxyCon, err := s.Client.Dial("tcp", s.DstAddr)
	if err != nil {
		logger.Errorf("ssh.Dial %s failed: %s\n", s.DstAddr, err)
		return
	}
	go func() {
		defer proxyCon.Close()
		if _, err := io.Copy(proxyCon, conn); err != nil && err != io.EOF {
			logger.Errorf("io.Copy local-> proxy err: %s\n", err)
		}
	}()
	if _, err := io.Copy(conn, proxyCon); err != nil && err != io.EOF {
		logger.Errorf("io.Copy proxy -> local err: %s\n", err)
	}
}

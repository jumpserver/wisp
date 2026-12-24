package cmd

import (
	"context"
	"net"
	"sync"
	"time"

	"google.golang.org/grpc"

	"github.com/jumpserver/wisp/pkg/logger"
	pb "github.com/jumpserver/wisp/protobuf-go/protobuf"
)

func NewServer(addr string, imp pb.ServiceServer) *Server {
	grpcSrv := grpc.NewServer()
	pb.RegisterServiceServer(grpcSrv, imp)
	return &Server{
		addr:       addr,
		impService: imp,
		grpcSrv:    grpcSrv,
		done:       make(chan struct{}),
	}
}

type Server struct {
	addr       string
	impService pb.ServiceServer
	grpcSrv    *grpc.Server

	once sync.Once
	done chan struct{}
}

func (s *Server) Run() error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	logger.Infof("Listen on: %s", s.addr)
	return s.grpcSrv.Serve(ln)
}

func (s *Server) Stop() {
	s.once.Do(func() {
		// Long-lived task streams must not prevent the uploader from draining.
		drained := make(chan struct{})
		go func() {
			s.grpcSrv.GracefulStop()
			close(drained)
		}()
		select {
		case <-drained:
		case <-time.After(3 * time.Second):
			logger.Warn("gRPC shutdown timed out")
			go s.grpcSrv.Stop()
		}
		close(s.done)
	})
}

func (s *Server) Wait() {
	<-s.done
}

func RunServer(ctx context.Context, srv *Server) {
	go func() {
		<-ctx.Done()
		srv.Stop()
	}()
	if err := srv.Run(); err != nil {
		logger.Fatalf("Server err: %s", err)
	}
}

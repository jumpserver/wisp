package impl

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jumpserver/koko/sdk-go/service"
	"github.com/jumpserver/wisp/cmd/common"
	pb "github.com/jumpserver/wisp/protobuf-go/protobuf"
)

func newSessionServer(t *testing.T, handler http.HandlerFunc) *JMServer {
	t.Helper()
	core := httptest.NewServer(handler)
	t.Cleanup(core.Close)
	client, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	j := NewJMServer(client, nil, common.NewBeatService(client, t.TempDir()), "")
	j.tokenTickets.Store("token", "ticket", time.Now().Add(time.Minute).Unix())
	return j
}

func TestCreateSessionDoesNotWaitForTicket(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	linked := make(chan struct{})
	j := newSessionServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case service.SessionListURL:
			fmt.Fprint(w, `{"id":"sid"}`)
		case service.TicketSessionURL:
			var link struct{ Session, Ticket string }
			if json.NewDecoder(r.Body).Decode(&link) != nil || link.Session != "sid" || link.Ticket != "ticket" {
				t.Error("unexpected ticket association")
			}
			close(linked)
			<-ctx.Done() // Hold the response until CreateSession has returned.
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	})
	resp, err := j.CreateSession(ctx, &pb.SessionCreateRequest{Data: &pb.Session{TokenId: "token"}})
	if _, ok := j.beat.GetSession("sid"); !ok || err != nil || resp.GetData().GetId() != "sid" || ctx.Err() != nil {
		t.Fatalf("session unavailable while ticket request is pending: %v", err)
	}
	select {
	case <-linked:
	case <-ctx.Done():
		t.Fatal("ticket association did not start")
	}
}

func TestCreateSessionCanceledDuringCreation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var finished atomic.Bool
	j := newSessionServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case service.SessionListURL:
			cancel()
			fmt.Fprint(w, `{"id":"sid"}`)
		case fmt.Sprintf(service.SessionDetailURL, "sid"):
			var patch struct {
				Finished bool `json:"is_finished"`
			}
			finished.Store(r.Method == http.MethodPatch && json.NewDecoder(r.Body).Decode(&patch) == nil && patch.Finished)
			fmt.Fprint(w, `{"id":"sid","is_finished":true}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	})
	_, err := j.CreateSession(ctx, &pb.SessionCreateRequest{Data: &pb.Session{TokenId: "token"}})
	if _, online := j.beat.GetSession("sid"); online || err != context.Canceled {
		t.Fatalf("online = %t, error = %v", online, err)
	}
	if !finished.Load() {
		t.Fatal("canceled session was not closed in Core")
	}
	if _, ok := j.tokenTickets.Take("token"); !ok {
		t.Fatal("canceled session consumed the ticket")
	}
}

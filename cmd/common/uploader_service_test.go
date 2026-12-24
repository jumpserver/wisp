package common

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	modelCommon "github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
	"github.com/jumpserver/koko/sdk-go/storage"
)

func queueCommand(t *testing.T, u *UploaderService, sid string, count *CommandCount) {
	t.Helper()
	if err := u.UploadCommand(t.Context(), &model.Command{SessionID: sid}, count); err != nil {
		t.Fatal(err)
	}
}

func TestUploadCommandCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, err := service.NewAuthJMService(service.JMSCoreHost("offline://core"))
		if err != nil {
			t.Fatal(err)
		}
		u := NewUploader(client, &model.TerminalConfig{})
		defer u.Stop()
		cmd, count := &model.Command{}, &CommandCount{}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := u.UploadCommand(ctx, cmd, count); err != context.Canceled {
			t.Fatalf("already canceled: %v", err)
		}
		// Leave the worker stopped so the next command waits for space.
		ctx, cancel = context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		for range 128 {
			if err := u.UploadCommand(ctx, cmd, count); err != nil {
				t.Fatal(err)
			}
		}
		if err := u.UploadCommand(ctx, cmd, count); err != context.DeadlineExceeded || count.pending.Load() != 128 {
			t.Fatalf("full queue: err=%v, pending=%d", err, count.pending.Load())
		}
	})
}

func TestFinishSessionCommandCount(t *testing.T) {
	var attempts, rejected atomic.Int32
	var status atomic.Int32
	var firstIDs atomic.Value
	tail := &CommandCount{}
	alert := &model.Command{SessionID: modelCommon.UUID(), RiskLevel: model.WarningLevel,
		CmdFilterAclId: modelCommon.UUID(), CmdGroupId: modelCommon.UUID()}
	var alertAttempts atomic.Int32
	retried, release := make(chan struct{}), make(chan struct{})
	reports := make(chan map[string]any, 20)
	invalid := modelCommon.UUID()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/"+invalid+"/") {
			rejected.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Path == service.NotificationCommandURL {
			var alerts []model.Command
			if json.NewDecoder(r.Body).Decode(&alerts) != nil || len(alerts) != 1 || alerts[0].CmdGroupId != alert.CmdGroupId {
				t.Error("expected only the matched ACL warning")
			}
			switch alertAttempts.Add(1) {
			case 1:
				if status.Load() != 0 {
					t.Error("notification preceded the shutdown upload")
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			case 2:
				close(retried)
				<-release // A slow retry must not extend Stop.
			default:
				t.Error("duplicate notification")
			}
			return
		}
		if r.Method == http.MethodPost {
			if code := status.Load(); code != 0 {
				if code == http.StatusBadGateway {
					status.Store(0) // Fail the first shutdown upload only.
				}
				w.WriteHeader(int(code))
				return
			}
			var events []storage.CommandEvent
			if r.Header.Get("X-JMS-Audit-Protocol") != "1" || json.NewDecoder(r.Body).Decode(&events) != nil || len(events) == 0 {
				t.Error("invalid audit upload")
				return
			}
			var ids []string
			for _, event := range events {
				if event.SessionID == "reject" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if !modelCommon.IsUUID(event.ID) || slices.Contains(ids, event.ID) {
					t.Error("expected unique execution IDs")
				}
				ids = append(ids, event.ID)
			}
			switch attempts.Add(1) {
			case 1:
				firstIDs.Store(ids)
				w.WriteHeader(http.StatusBadGateway)
				return
			case 2:
				if !slices.Equal(ids, firstIDs.Load().([]string)) {
					t.Error("execution IDs changed on retry")
				}
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"audit_protocol": 1, "routing": "component", "event_ids": ids,
				"disposition": "stored", "storage": map[string]string{"type": "server"},
			})
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		reports <- body
		if code := status.Load(); code != 0 {
			if code == http.StatusNoContent {
				status.Store(0) // Only one session misses its acknowledgement.
			}
			w.WriteHeader(int(code))
			return
		}
		n, _ := body["command_amount"].(float64)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": path.Base(r.URL.Path), "is_finished": true, "has_command": n > 0,
		})
	}))
	defer server.Close()
	defer close(release)
	client, err := service.NewAuthJMService(service.JMSCoreHost(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	u := NewUploader(client, &model.TerminalConfig{})
	u.Start()
	defer u.Stop()
	dir := t.TempDir()
	beat := NewBeatService(client, dir)
	for _, sid := range []string{"a", "b", "empty", "null"} {
		beat.StoreSessionId(&SessionToken{Session: model.Session{ID: sid}})
	}
	finish := func(sid string, expected any) {
		t.Helper()
		if err := u.FinishSession(t.Context(), sid, modelCommon.NewNowUTCTime(), beat.CommandCount(sid)); err != nil {
			t.Fatal(err)
		}
		if report := <-reports; report["command_amount"] != expected || report["is_finished"] != true {
			t.Fatalf("session %s: %v", sid, report)
		}
	}
	// The first batch fails, then the finish marker retries with the same IDs.
	for _, sid := range []string{"a", "b", "a", "b", "a"} {
		queueCommand(t, u, sid, beat.CommandCount(sid))
	}
	finish("a", 3.0)
	beat.RemoveSessionId("a")
	amounts := beat.GetStatusData().(map[string]any)["payload"].(model.HeartbeatData).CommandAmounts
	if zero, ok := amounts["empty"]; !ok || zero != 0 || amounts["b"] != 2 || len(amounts) != 3 {
		t.Fatalf("unexpected heartbeat totals: %v", amounts)
	}
	finish("b", 2.0)
	finish("empty", 0.0)
	finish("recovered", nil)
	queueCommand(t, u, "a", beat.CommandCount("a"))
	u.flushCommands(t.Context())
	beat.reportRecent()
	if beat.needsReport() {
		t.Fatal("acknowledged counts should not start another retry")
	}
	if report := <-reports; report["command_amount"] != 4.0 || report["is_finished"] != nil {
		t.Fatalf("late report: %v", report)
	}
	beat.StoreSessionId(&SessionToken{Session: model.Session{ID: "retry"}})
	status.Store(http.StatusServiceUnavailable)
	if err := u.FinishSession(t.Context(), "retry", modelCommon.ParseUnixTime(123), beat.CommandCount("retry")); err == nil {
		t.Fatal("expected failed close")
	}
	first := <-reports
	beat.RemoveSessionId("retry")
	status.Store(0)
	queueCommand(t, u, "retry", beat.CommandCount("retry"))
	u.flushCommands(t.Context())
	beat.reportRecent()
	beat.reportRecent()
	if retry := <-reports; retry["command_amount"] != 1.0 || retry["date_end"] != first["date_end"] || retry["is_finished"] != true || len(reports) != 0 {
		t.Fatalf("unexpected close retry: %v", retry)
	}
	// Restart after storage succeeded, before the next heartbeat or close.
	sid := modelCommon.UUID()
	beat.StoreSessionId(&SessionToken{Session: model.Session{ID: sid}})
	for range 2 {
		queueCommand(t, u, sid, beat.CommandCount(sid))
	}
	u.flushCommands(t.Context())
	saveCommandCount(beat.checkpoints.path(invalid), 1)
	restarted := NewBeatService(client, dir)
	saveCommandCount(restarted.checkpoints.path(modelCommon.UUID()), 4)
	status.Store(http.StatusNoContent)
	restarted.reportRecent()
	status.Store(0)
	restarted.reportRecent()
	restarted.reportRecent()
	if len(reports) != 2 || rejected.Load() != 1 {
		t.Fatalf("expected only temporary errors to retry, reports=%d rejected=%d", len(reports), rejected.Load())
	}
	for range 2 {
		if report := <-reports; report["command_amount"] != 2.0 || len(report) != 1 {
			t.Fatalf("unexpected recovered total: %v", report)
		}
	}
	u.updateBackendCfg(&model.TerminalConfig{CommandStorage: model.CommandConfig{TypeName: "null"}})
	queueCommand(t, u, "null", beat.CommandCount("null"))
	finish("null", 0.0)

	u.updateBackendCfg(&model.TerminalConfig{})
	status.Store(http.StatusBadRequest)
	retry := &CommandCount{}
	queueCommand(t, u, "retry-on-stop", retry)
	u.flushCommands(t.Context())
	status.Store(http.StatusBadGateway)
	local := &model.Command{SessionID: alert.SessionID, RiskLevel: model.RejectLevel}
	for _, cmd := range []*model.Command{local, alert} {
		if err := u.UploadCommand(t.Context(), cmd, tail); err != nil {
			t.Fatal(err)
		}
	}
	u.Stop()
	if retry.stored.Load() != 1 || tail.stored.Load() != 2 || tail.pending.Load() != 0 {
		t.Fatal("filtering alerts lost an audit record")
	}
	select {
	case <-retried:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not retry the failed notification")
	}
	select {
	case <-u.expired:
		t.Fatal("shutdown waited for the notification retry")
	default:
	}

	t.Run("shutdown isolates rejected commands across batches", func(t *testing.T) {
		batch := make([]commandUpload, 2*commandBatchSize+1)
		count := &CommandCount{}
		count.pending.Store(int64(len(batch)))
		for i := range batch {
			batch[i] = commandUpload{Command: &model.Command{SessionID: "tail"}, count: count}
		}
		batch[0].SessionID, batch[commandBatchSize].SessionID = "reject", "reject"
		store := u.getCommandBackend()
		pending := u.drainCommands(store, batch, 0)
		if len(pending) != 2*commandBatchSize || count.stored.Load() != 1 {
			t.Fatal("a failed first batch blocked later batches")
		}
		id := pending[0].id
		pending = u.drainCommands(store, pending, 1)
		pending = u.drainCommands(store, pending, 2)
		if len(pending) != 2 || pending[0].id != id || count.pending.Load() != 2 || count.stored.Load() != int64(len(batch)-2) {
			t.Fatal("shutdown retry lost or double-counted commands")
		}
	})

	t.Run("heartbeat retry budget", func(t *testing.T) {
		b := NewBeatService(client, t.TempDir())
		// Six uploads finish after their sessions have been evicted.
		var late []*CommandCount
		for i := range len(b.recent) + 6 {
			id := modelCommon.UUID()
			b.StoreSessionId(&SessionToken{Session: model.Session{ID: id}})
			c := b.CommandCount(id)
			c.end = modelCommon.NewNowUTCTime()
			b.RemoveSessionId(id)
			switch {
			case i < 6:
				c.pending.Add(1)
				late = append(late, c)
			case i < 15:
				c.dirty.Store(true)
			}
		}
		for _, c := range late {
			c.complete(1, 1)
		}
		status.Store(http.StatusServiceUnavailable)
		if !b.reportRecent() || len(reports) != 1 {
			t.Fatal("expected retries to stop on a Core outage")
		}
		<-reports
		status.Store(http.StatusNoContent)
		if !b.reportRecent() || len(reports) != 10 {
			t.Fatal("unconfirmed reports should back off without blocking disk recovery")
		}
		recovered := 0
		for range 10 {
			if report := <-reports; report["command_amount"] == 1.0 && len(report) == 1 {
				recovered++
			}
		}
		b.reportRecent()
		if recovered != 5 || len(reports) != 6 || b.needsReport() {
			t.Fatal("pending files and recent sessions must both make progress")
		}
	})
}

func TestFlushRetryBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A non-HTTP scheme fails immediately without real network I/O.
		client, err := service.NewAuthJMService(service.JMSCoreHost("offline://core"))
		if err != nil {
			t.Fatal(err)
		}
		u := NewUploader(client, &model.TerminalConfig{})
		u.Start()
		defer u.Stop()
		oldest, next := &CommandCount{}, &CommandCount{}
		queueCommand(t, u, "first", oldest)
		queueCommand(t, u, "second", next)
		for range 7 {
			u.flushCommands(t.Context())
		}
		if oldest.pending.Load() != 1 {
			t.Fatal("repeated closes consumed the upload retry budget")
		}
		// The initial flush plus six periodic retries evicts only the oldest.
		time.Sleep(time.Minute)
		synctest.Wait()
		if oldest.pending.Load() != 0 || oldest.stored.Load() != 0 || next.pending.Load() != 1 {
			t.Fatal("expected only the oldest unconfirmed command to be dropped")
		}
		u.Stop()
		if next.pending.Load() != 1 {
			t.Fatal("shutdown inherited the previous failure count and evicted another command")
		}
	})
}

type partialStorage struct{}

func (partialStorage) TypeName() string { return "es" }

func (partialStorage) BulkSave(cmds []*model.Command) error {
	if len(cmds) == 3 {
		// One confirmed, one unknown and one explicitly rejected.
		return &storage.PartialBulkError{Stored: 1, Failed: cmds[2:]}
	}
	return nil
}

func TestPartialCommandCounts(t *testing.T) {
	a, b := &CommandCount{}, &CommandCount{}
	var batch []commandUpload
	for _, count := range []*CommandCount{a, b, a, a} {
		count.pending.Add(1)
		batch = append(batch, commandUpload{Command: &model.Command{}, count: count})
	}
	last := batch[3].Command
	u := &UploaderService{}
	retry := u.uploadCommands(partialStorage{}, batch)
	if len(retry) != 1 || retry[0].Command != last || a.stored.Load() != 1 || b.stored.Load() != 1 ||
		a.pending.Load() != 1 || b.pending.Load() != 0 {
		t.Fatal("partial write mixed sessions or retried an unconfirmed command")
	}
	if len(u.uploadCommands(partialStorage{}, retry)) != 0 || a.stored.Load() != 2 || a.pending.Load() != 0 {
		t.Fatal("retry did not settle the remaining command")
	}
}

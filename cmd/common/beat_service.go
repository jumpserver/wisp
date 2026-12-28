package common

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
	"github.com/jumpserver/wisp/pkg/logger"
)

func NewBeatService(apiClient *service.JMService, dataDir string) *BeatService {
	return &BeatService{
		sessMap:     make(map[string]*SessionToken),
		apiClient:   apiClient,
		checkpoints: newCommandCheckpoints(dataDir),
		taskChans:   make(map[string]*TaskChanContext),
	}
}

type SessionToken struct {
	model.Session
	TokenId  string
	invalid  bool
	commands *CommandCount
}

type TaskChanContext struct {
	Id     string
	Ctx    context.Context
	TaskCh chan *model.TerminalTask
}

type BeatService struct {
	sessMap map[string]*SessionToken
	// A command RPC can arrive after Magnus times out waiting for uploads.
	// Retain only recent totals, without keeping sessions or tokens alive.
	recent [512]struct {
		sid      string
		commands *CommandCount
	}
	nextRecent  int
	reporting   atomic.Bool
	reportFrom  int
	nextReport  time.Time
	backoff     time.Duration
	checkpoints *commandCheckpoints

	apiClient *service.JMService

	taskChans map[string]*TaskChanContext

	sync.Mutex
}

const (
	wsHeartbeatInterval = 30 * time.Second
	wsReconnectDelay    = 10 * time.Second
)

func (b *BeatService) KeepHeartBeat() {
	for {
		ws, err := b.apiClient.GetWsClient()
		if err != nil {
			logger.Errorf("Start ws client failed: %s", err)
			time.Sleep(wsReconnectDelay)
			continue
		}
		logger.Info("Start ws client success")
		b.serveWs(ws, wsHeartbeatInterval)
		logger.Info("Ws client closed")
		time.Sleep(wsReconnectDelay)
	}
}

func (b *BeatService) serveWs(ws *websocket.Conn, interval time.Duration) {
	b.serveWsWith(ws, interval, b.sendStatus)
}

func (b *BeatService) serveWsWith(
	ws *websocket.Conn,
	interval time.Duration,
	sendStatus func(*websocket.Conn) error,
) {
	defer ws.Close()
	done := make(chan struct{})
	go b.receiveWsTask(ws, done)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	closeAndWait := func() {
		_ = ws.Close()
		<-done
	}
	if err1 := sendStatus(ws); err1 != nil {
		logger.Errorf("Ws client send heartbeat data failed: %s", err1)
		closeAndWait()
		return
	}
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if err1 := sendStatus(ws); err1 != nil {
				logger.Errorf("Ws client write stat data failed: %s", err1)
				closeAndWait()
				return
			}
			logger.Debug("Ws client send heartbeat success")
		}
	}
}

func (b *BeatService) sendStatus(ws *websocket.Conn) error {
	if err := ws.WriteJSON(b.GetStatusData()); err != nil {
		return err
	}
	b.retryReports()
	return nil
}

// Reconnects share the same retry window as periodic heartbeats.
func (b *BeatService) retryReports() {
	if !b.needsReport() || !b.reporting.CompareAndSwap(false, true) {
		return
	}
	now := time.Now()
	if now.Before(b.nextReport) {
		b.reporting.Store(false)
		return
	}
	go func() {
		defer b.reporting.Store(false)
		const interval = 30 * time.Second
		if b.reportRecent() {
			b.backoff = min(5*time.Minute, max(interval, b.backoff*2))
			b.nextReport = time.Now().Add(b.backoff)
		} else {
			b.backoff = 0
			b.nextReport = now.Add(interval)
		}
	}()
}

func (b *BeatService) needsReport() bool {
	if b.checkpoints != nil && b.checkpoints.pending.Load() {
		return true
	}
	b.Lock()
	defer b.Unlock()
	for _, entry := range b.recent {
		if entry.commands != nil && entry.commands.dirty.Load() {
			return true
		}
	}
	return false
}

// Share a request budget between late writes, failed closes and recovery.
func (b *BeatService) reportRecent() (backoff bool) {
	b.Lock()
	recent := b.recent
	b.Unlock()
	const limit = 10
	budget, reserved := limit, 0
	if b.checkpoints != nil && b.checkpoints.pending.Load() {
		reserved = limit / 2
	}
	for range recent {
		entry := recent[b.reportFrom]
		b.reportFrom = (b.reportFrom + 1) % len(recent)
		if entry.commands != nil && entry.commands.dirty.Load() {
			if stop, err := entry.commands.report(b.apiClient, entry.sid, common.UTCTime{}); err != nil {
				logger.Errorf("Retry session %s command total failed: %s", entry.sid, err)
				if stop {
					return true
				}
				backoff = backoff || entry.commands.dirty.Load()
			}
			budget--
			if budget == reserved {
				break
			}
		}
	}
	diskBackoff := budget > 0 && b.checkpoints.recover(b.apiClient, budget)
	return backoff || diskBackoff
}

func (b *BeatService) receiveWsTask(ws *websocket.Conn, done chan struct{}) {
	defer close(done)
	for {
		msgType, message, err2 := ws.ReadMessage()
		if err2 != nil {
			logger.Errorf("Ws client read err: %s", err2)
			return
		}
		switch msgType {
		case websocket.PingMessage,
			websocket.PongMessage:
			logger.Debug("Ws client ping/pong Message")
			continue
		case websocket.CloseMessage:
			logger.Debug("Ws client close Message")
			return
		}
		var tasks []model.TerminalTask
		if err := json.Unmarshal(message, &tasks); err != nil {
			logger.Errorf("Ws client Unmarshal failed: %s", err)
			continue
		}
		if len(tasks) != 0 {
			for i := range tasks {
				b.sendTask(&tasks[i])
			}
		}
	}
}

func (b *BeatService) GetStatusData() interface{} {
	sessions, amounts := b.sessionStats()
	payload := model.HeartbeatData{
		SessionOnlineIds: sessions,
		CommandAmounts:   amounts,
		CpuUsed:          common.CpuLoad1Usage(),
		MemoryUsed:       common.MemoryUsagePercent(),
		DiskUsed:         common.DiskUsagePercent(),
		SessionOnline:    len(sessions),
	}
	return map[string]interface{}{
		"type":    "status",
		"payload": payload,
	}
}

func (b *BeatService) sessionStats() ([]string, map[string]int64) {
	b.Lock()
	defer b.Unlock()
	sids := make([]string, 0, len(b.sessMap))
	amounts := make(map[string]int64, len(b.sessMap))
	for sid, sess := range b.sessMap {
		sids = append(sids, sid)
		amounts[sid] = sess.commands.stored.Load()
	}
	return sids, amounts
}

func (b *BeatService) StoreSessionId(sess *SessionToken) {
	b.Lock()
	defer b.Unlock()
	sess.commands = &CommandCount{path: b.checkpoints.path(sess.ID)}
	b.sessMap[sess.ID] = sess
}

func (b *BeatService) CommandCount(sid string) *CommandCount {
	b.Lock()
	defer b.Unlock()
	if sess := b.sessMap[sid]; sess != nil {
		return sess.commands
	}
	for i := range b.recent {
		if b.recent[i].sid == sid {
			return b.recent[i].commands
		}
	}
	return nil
}

func (b *BeatService) GetSessions() []*SessionToken {
	b.Lock()
	defer b.Unlock()
	sids := make([]*SessionToken, 0, len(b.sessMap))
	for sid := range b.sessMap {
		sids = append(sids, b.sessMap[sid])
	}
	return sids
}

func (b *BeatService) GetSession(id string) (SessionToken, bool) {
	b.Lock()
	defer b.Unlock()
	session, ok := b.sessMap[id]
	if !ok || session == nil {
		return SessionToken{}, false
	}
	return *session, true
}

func (b *BeatService) RemoveSessionId(sid string) {
	b.Lock()
	var evicted *CommandCount
	if sess := b.sessMap[sid]; sess != nil {
		entry := &b.recent[b.nextRecent]
		evicted = entry.commands
		entry.sid, entry.commands = sid, sess.commands
		b.nextRecent = (b.nextRecent + 1) % len(b.recent)
	}
	delete(b.sessMap, sid)
	b.Unlock()
	if evicted != nil {
		evicted.fileMu.Lock()
		evicted.overflow = b.checkpoints
		evicted.stageOverflow()
		evicted.fileMu.Unlock()
	}
}

func (b *BeatService) GetTerminalTaskChan(ctx context.Context) <-chan *model.TerminalTask {
	b.Lock()
	defer b.Unlock()
	taskCtx := &TaskChanContext{
		Id:     common.UUID(),
		Ctx:    ctx,
		TaskCh: make(chan *model.TerminalTask, 5),
	}
	b.taskChans[taskCtx.Id] = taskCtx
	return taskCtx.TaskCh
}

func (b *BeatService) FinishTask(taskId string) error {
	return b.apiClient.FinishTask(taskId)
}

func (b *BeatService) KeepCheckTokens() {
	for {
		time.Sleep(5 * time.Minute)
		sessions := b.GetSessions()
		tokens := make(map[string]model.TokenCheckStatus, len(sessions))
		for _, s := range sessions {
			if s.TokenId == "" {
				logger.Infof("Check session %s token id empty", s.ID)
				continue
			}
			ret, ok := tokens[s.TokenId]
			if ok {
				b.handleTokenCheck(s, &ret)
				continue
			}
			ret, err := b.apiClient.CheckTokenStatus(s.TokenId)
			if err != nil && ret.Code == "" {
				logger.Errorf("Check token status failed: %s", err)
				continue
			}
			tokens[s.TokenId] = ret
			b.handleTokenCheck(s, &ret)
		}
	}
}

func (b *BeatService) sendTask(task *model.TerminalTask) {
	b.Lock()
	defer b.Unlock()
	taskChans := make([]string, 0, len(b.taskChans))
	for i := range b.taskChans {
		taskChanCtx := b.taskChans[i]
		select {
		case <-taskChanCtx.Ctx.Done():
			close(taskChanCtx.TaskCh)
			taskChans = append(taskChans, taskChanCtx.Id)
			continue
		default:

		}
		select {
		case taskChanCtx.TaskCh <- task:
		default:
			logger.Errorf("Task channel is full, discard task %+v", task)
		}
	}
	for _, id := range taskChans {
		delete(b.taskChans, id)
	}
}

func (b *BeatService) handleTokenCheck(session *SessionToken, tokenStatus *model.TokenCheckStatus) {
	var action string
	switch tokenStatus.Code {
	case model.CodePermOk:
		action = model.TaskPermValid
		if !session.invalid {
			return
		}
		session.invalid = false
	default:
		if session.invalid {
			return
		}
		session.invalid = true
		action = model.TaskPermExpired
	}
	task := model.TerminalTask{
		Name:        action,
		Args:        session.ID,
		TokenStatus: *tokenStatus,
	}
	b.sendTask(&task)
}

package common

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	modelCommon "github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
	"github.com/jumpserver/koko/sdk-go/storage"
	"github.com/jumpserver/wisp/pkg/logger"
)

func NewUploader(apiClient *service.JMService,
	cfg *model.TerminalConfig) *UploaderService {
	uploader := UploaderService{
		commandChan: make(chan commandUpload, 128),
		apiClient:   apiClient,
		receipts:    storage.NewCommandReceiptStorage(apiClient),
		closed:      make(chan struct{}),
		expired:     make(chan struct{}),
	}
	uploader.updateBackendCfg(cfg)
	return &uploader
}

type UploaderService struct {
	commandChan chan commandUpload
	closed      chan struct{}
	expired     chan struct{}
	apiClient   *service.JMService
	receipts    *storage.CommandReceiptStorage

	terminalCfg atomic.Value // *model.TerminalConfig

	wg       sync.WaitGroup
	stopOnce sync.Once
}

type CommandCount struct {
	pending  atomic.Int64
	stored   atomic.Int64
	dirty    atomic.Bool
	fileMu   sync.Mutex
	path     string
	overflow *commandCheckpoints

	mu       sync.Mutex
	end      modelCommon.UTCTime
	finished bool
}

type commandUpload struct {
	*model.Command
	id      string
	count   *CommandCount
	flushed chan struct{}
}

func (u *UploaderService) Start() {
	u.wg.Add(2)
	go u.run()
	go u.watchConfig()
}

func (u *UploaderService) watchConfig() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	defer u.wg.Done()
	for {
		select {
		case <-u.closed:
			logger.Info("Uploader service watch config task done")
			return
		case <-ticker.C:
			termCfg, err := u.apiClient.GetTerminalConfig()
			if err != nil {
				logger.Errorf("Uploader service watch config err: %s", err)
				continue
			}
			u.updateBackendCfg(&termCfg)
		}
	}
}

func (u *UploaderService) updateBackendCfg(termCfg *model.TerminalConfig) {
	u.terminalCfg.Store(termCfg)
}

func (u *UploaderService) getCommandBackend() storage.CommandStorage {
	cfg := u.terminalCfg.Load().(*model.TerminalConfig)
	return NewCommandBackend(u.apiClient, cfg)
}

func (u *UploaderService) getReplayBackend() storage.ReplayStorage {
	cfg := u.terminalCfg.Load().(*model.TerminalConfig)
	return NewReplayBackend(u.apiClient, &cfg.ReplayStorage)
}

func (u *UploaderService) GetTerminalSetting() model.TerminalConfig {
	cfg := u.terminalCfg.Load().(*model.TerminalConfig)
	return *cfg
}

const commandBatchSize = 5

func canNotifyCommand(command *model.Command) bool {
	validID := func(id string) bool { return len(id) == 36 && modelCommon.IsUUID(id) }
	return command.RiskLevel >= model.WarningLevel && command.RiskLevel < model.ReviewAccept &&
		validID(command.CmdFilterAclId) && validID(command.CmdGroupId) && validID(command.SessionID)
}

func (u *UploaderService) run() {
	batch := make([]commandUpload, 0, 10)
	var notifications []*model.Command
	var shutdownAlerts []commandNotification
	appendCommand := func(p commandUpload) {
		if canNotifyCommand(p.Command) {
			notifications = append(notifications, p.Command)
		}
		batch = append(batch, p)
	}
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	defer u.wg.Done()
	failures := 0
	var retryAt time.Time
	var batchFlushed bool
	var flushed chan struct{}
running:
	for {
		if flushed != nil {
			close(flushed)
			flushed = nil
		}
		select {
		case <-u.closed:
			break running
		case p := <-u.commandChan:
			if p.flushed != nil {
				flushed = p.flushed
				// Concurrent session closes share one attempt for an unchanged batch.
				if batchFlushed && time.Now().Before(retryAt) {
					continue
				}
				break
			}
			batchFlushed = false
			appendCommand(p)
			if len(batch) < commandBatchSize {
				continue
			}
		case <-ticker.C:
		}
		if len(batch) == 0 {
			continue
		}
		if !waitForUpload(retryAt, u.closed) {
			break
		}
		batchFlushed = flushed != nil
		if len(notifications) > 0 {
			alert := u.notifyCommands(notifications)
			select {
			case err := <-alert.done:
				if err == nil {
					notifications = notifications[:0]
				}
			case <-u.closed:
				// The in-flight request owns this slice until it returns.
				shutdownAlerts = append(shutdownAlerts, alert)
				notifications = nil
				break running
			}
		}
		batch = u.uploadCommands(u.getCommandBackend(), batch)
		if len(batch) == 0 {
			failures = 0
			continue
		}
		failures++
		retryAt = commandRetryTime(failures)
		if failures < 7 {
			continue
		}
		select {
		case <-u.closed:
			break running
		default:
		}
		// Like KoKo, evict the oldest unconfirmed command during normal operation.
		logger.Errorf("Session %s: dropping oldest unconfirmed command after %d failures", batch[0].SessionID, failures)
		batch[0].count.complete(1, 0)
		batch = batch[1:]
		if len(batch) == 0 {
			failures = 0
			retryAt = time.Time{}
		}
	}

	// gRPC has stopped accepting commands. Only the shutdown deadline limits retries.
	for len(u.commandChan) > 0 {
		if p := <-u.commandChan; p.flushed == nil {
			appendCommand(p)
		}
	}
	for round := 0; len(batch) > 0 && waitForUpload(retryAt, u.expired); round++ {
		for _, alert := range shutdownAlerts {
			alert.retryIfFailed()
		}
		batch = u.drainCommands(u.getCommandBackend(), batch, round)
		if round == 0 && len(notifications) > 0 {
			shutdownAlerts = append(shutdownAlerts, u.notifyCommands(notifications))
		}
		retryAt = commandRetryTime(round + 1)
	}
}

type commandNotification struct {
	done <-chan error
	send func()
}

// Reuse command retry rounds without making Stop wait for another request.
func (n commandNotification) retryIfFailed() {
	select {
	case err := <-n.done:
		if err != nil {
			go n.send()
		}
	default:
	}
}

func (u *UploaderService) notifyCommands(commands []*model.Command) commandNotification {
	done := make(chan error, 1)
	send := func() {
		err := u.apiClient.NotifyCommand(commands)
		if err != nil {
			logger.Errorf("Uploader service command notify err: %s", err)
		}
		done <- err
	}
	u.wg.Go(send)
	return commandNotification{done: done, send: send}
}

func commandRetryTime(failures int) time.Time {
	return time.Now().Add(100 * time.Millisecond << min(failures-1, 4))
}

func waitForUpload(at time.Time, stop <-chan struct{}) bool {
	if delay := time.Until(at); delay > 0 {
		select {
		case <-time.After(delay):
		case <-stop:
			return false
		}
	}
	select {
	case <-stop:
		return false
	default:
		return true
	}
}

// Halve the batch size each round to isolate rejections across multiple batches.
func (u *UploaderService) drainCommands(store storage.CommandStorage, batch []commandUpload, round int) []commandUpload {
	size := max(1, commandBatchSize>>round)
	failures := 0
	var next time.Time
	retry := batch[:0]
	for len(batch) > 0 && waitForUpload(next, u.expired) {
		n := min(size, len(batch))
		if failures > 1 {
			// Probe with one command while backing off in case Core is unavailable.
			n = 1
		}
		failed := u.uploadCommands(store, batch[:n:n])
		batch = batch[n:]
		if len(failed) == 0 {
			failures = 0
			continue
		}
		retry = append(retry, failed...)
		failures++
		if failures > 1 {
			next = commandRetryTime(failures - 1)
		}
	}
	return retry
}

// Return only commands safe to retry, in their original order.
func (u *UploaderService) uploadCommands(store storage.CommandStorage, batch []commandUpload) []commandUpload {
	backend := store.TypeName()
	// Keep using the receipt protocol if configuration changes after a lost ACK.
	if backend == "server" || (backend != "null" && batch[0].id != "") {
		events := make([]storage.CommandEvent, len(batch))
		for i := range batch {
			if batch[i].id == "" {
				batch[i].id = modelCommon.UUID()
			}
			events[i] = storage.CommandEvent{ID: batch[i].id, Command: batch[i].Command}
		}
		stored, err := u.receipts.Save(events)
		if err != nil {
			logger.Errorf("Upload commands: %s", err)
			return batch
		}
		totals := make(map[*CommandCount]int)
		for _, item := range batch {
			totals[item.count]++
		}
		for count, n := range totals {
			if stored {
				count.complete(n, n)
			} else {
				count.complete(n, 0)
			}
		}
		return batch[:0]
	}

	// The SDK returns a stored total, not per-item success IDs. Keep partial
	// writes from one session out of another session's count.
	groups := make(map[*CommandCount][]*model.Command)
	for _, item := range batch {
		groups[item.count] = append(groups[item.count], item.Command)
	}
	retry := make(map[*model.Command]bool)
	for count, commands := range groups {
		result, err := storage.UploadCommands(u.apiClient, store, commands)
		if err != nil {
			logger.Errorf("Upload commands to %s: %s", backend, err)
		}
		count.complete(len(commands)-len(result.Retry), result.Stored)
		for _, cmd := range result.Retry {
			retry[cmd] = true
		}
	}
	return slices.DeleteFunc(batch, func(item commandUpload) bool { return !retry[item.Command] })
}

const dateTimeFormat = "2006-01-02"

func (u *UploaderService) UploadReplay(sid, replayPath string) error {
	if !HaveFile(replayPath) {
		logger.Errorf("Replay file not found: %s ", replayPath)
		return fmt.Errorf("not found %s", replayPath)
	}
	sess, err := u.apiClient.GetSessionById(sid)
	if err != nil {
		logger.Errorf("Retrieve session %s detail failed:  %s", sid, err)
		return err
	}
	u.recordingSessionLifecycleReplay(sid, model.ReplayUploadStart, "")
	today := sess.DateStart.UTC().Format(dateTimeFormat)
	absGzFile := replayPath
	if !isGzipFile(absGzFile) {
		absGzFile = absGzFile + model.SuffixGz
		if err = modelCommon.CompressToGzipFile(replayPath, absGzFile); err != nil {
			logger.Errorf("Gzip Compress replay file %s failed: %s", replayPath, err)
			return err
		}
		defer os.Remove(replayPath)
		logger.Infof("Gzip Compress completed and will remove %s", replayPath)
	}
	replayBackend := u.getReplayBackend()
	gzFilename := filepath.Base(absGzFile)
	target := strings.Join([]string{today, gzFilename}, "/")
	replayBackendName := replayBackend.TypeName()
	if replayBackendName == "null" {
		reason := string(model.ReasonErrNullStorage)
		u.recordingSessionLifecycleReplay(sid, model.ReplayUploadFailure, reason)
		_ = os.Remove(absGzFile)
		return nil
	}

	fileInfo, err := os.Stat(absGzFile)
	if err != nil {
		logger.Errorf("Uploader service replay file %s stat failed: %s", absGzFile, err)
		return err
	}

	err = replayBackend.Upload(absGzFile, target)
	if err != nil && replayBackendName != "server" {
		u.recordingSessionLifecycleReplay(sid, model.ReplayUploadFailure, err.Error())
		logger.Errorf("Uploader service replay backend %s error %s", replayBackendName, err)
		logger.Errorf("Switch default server to upload replay %s.", absGzFile)
		replayBackendName = "server"
		u.recordingSessionLifecycleReplay(sid, model.ReplayUploadStart, "")
		err = u.apiClient.Upload(sid, absGzFile)
	}
	if err != nil {
		u.recordingSessionLifecycleReplay(sid, model.ReplayUploadFailure, err.Error())
		logger.Errorf("Uploader service replay %s uploaded error: %s", absGzFile, err)
		return err
	}
	u.recordingSessionLifecycleReplay(sid, model.ReplayUploadSuccess, "")
	logger.Infof("Uploader service replay file %s upload to %s", absGzFile, replayBackendName)
	if _, err = u.apiClient.FinishReplyWithSize(sid, fileInfo.Size()); err != nil {
		logger.Errorf("Finish %s replay api failed: %s", sid, err)
		return err
	}
	if err = os.Remove(absGzFile); err != nil {
		logger.Errorf("Remove replay file %s failed: %s", absGzFile, err)
	}
	return nil
}

func (u *UploaderService) UploadCommand(ctx context.Context, cmd *model.Command, count *CommandCount) error {
	// Do not enqueue an already canceled request even when the queue has room.
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-u.closed:
		return io.ErrClosedPipe
	default:
	}
	if count != nil {
		count.pending.Add(1)
	}
	select {
	case u.commandChan <- commandUpload{Command: cmd, count: count}:
		return nil
	case <-ctx.Done():
		count.complete(1, 0)
		return ctx.Err()
	case <-u.closed:
		count.complete(1, 0)
		return io.ErrClosedPipe
	}
}

func (c *CommandCount) complete(done, stored int) {
	if c == nil || done == 0 {
		return
	}
	c.fileMu.Lock()
	defer c.fileMu.Unlock()
	if stored > 0 {
		saveCommandCount(c.path, c.stored.Add(int64(stored)))
		c.dirty.Store(true)
	}
	c.pending.Add(-int64(done))
	c.stageOverflow()
}

func (u *UploaderService) flushCommands(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	flushed := make(chan struct{})
	select {
	case u.commandChan <- commandUpload{flushed: flushed}:
	case <-ctx.Done():
		return
	case <-u.closed:
		return
	}
	select {
	case <-flushed:
	case <-ctx.Done():
	case <-u.closed:
	}
}

func (u *UploaderService) FinishSession(ctx context.Context, sid string, end modelCommon.UTCTime, count *CommandCount) error {
	if count == nil {
		// Sessions recovered after restart have no reliable local total.
		_, err := u.apiClient.SessionFinished(sid, end)
		return err
	}
	if count.pending.Load() > 0 {
		u.flushCommands(ctx)
	}
	_, err := count.report(u.apiClient, sid, end)
	return err
}

func (c *CommandCount) report(client *service.JMService, sid string, end modelCommon.UTCTime) (stop bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.end.IsZero() {
		c.end = end
	}
	amount := c.stored.Load()
	if c.end.IsZero() || (c.finished && !c.dirty.Load()) {
		return false, nil
	}
	var dateEnd *modelCommon.UTCTime
	if !c.finished {
		dateEnd = &c.end
	}
	_, resp, err := client.ReportSessionCommandAmount(sid, amount, dateEnd)
	// A delayed write may have completed during the PATCH.
	c.fileMu.Lock()
	defer c.fileMu.Unlock()
	if err != nil {
		retry, stop := commandReportFailure(resp)
		c.dirty.Store(c.stored.Load() != amount || retry)
		return stop, err
	}
	c.finished = true
	if c.stored.Load() == amount {
		c.dirty.Store(false)
		clearCommandCount(c.path)
	}
	return false, nil
}

func (u *UploaderService) UploadRemainReplays(replayDir string) {
	allRemainReplays := scanRemainReplays(u.apiClient, replayDir)
	if len(allRemainReplays) <= 0 {
		return
	}
	logger.Infof("Start to upload %d replay files 10 min later", len(allRemainReplays))
	time.Sleep(10 * time.Minute)
	logger.Debugf("Upload Remain %d replay files", len(allRemainReplays))
	for replayPath := range allRemainReplays {
		remainReplay := allRemainReplays[replayPath]
		u.recordingSessionLifecycleReplay(remainReplay.Id, model.ReplayUploadStart, "")
		if err := u.uploadRemainReplay(&remainReplay); err != nil {
			logger.Errorf("Uploader service clean remain replay %s failed: %s",
				replayPath, err)
			u.recordingSessionLifecycleReplay(remainReplay.Id, model.ReplayUploadFailure, err.Error())
			continue
		}
		u.recordingSessionLifecycleReplay(remainReplay.Id, model.ReplayUploadSuccess, "")
		logger.Infof("Uploader service upload replay %s success", replayPath)
		// 上传完成 删除原录像文件

		fileInfo, err := os.Stat(replayPath)
		if err != nil {
			logger.Errorf("Uploader service replay file %s stat failed: %s", replayPath, err)
			continue
		}
		if _, err := u.apiClient.FinishReplyWithSize(remainReplay.Id, fileInfo.Size()); err != nil {
			logger.Errorf("Uploader service notify session %s replay finished failed: %s",
				remainReplay.Id, err)
		}
		if err := os.Remove(replayPath); err != nil {
			logger.Errorf("Uploader service clean remain replay %s failed: %s",
				replayPath, err)
		}
	}
	logger.Infof("Uploader service upload remain replay files done")
}

func (u *UploaderService) recordingSessionLifecycleReplay(sid string, event model.LifecycleEvent, msgErr string) {
	logObj := model.SessionLifecycleLog{Reason: msgErr}
	if err := u.apiClient.RecordSessionLifecycleLog(sid, event, logObj); err != nil {
		logger.Errorf("Record session %s activity %s failed: %s", sid, event, err)
	}
}

func (u *UploaderService) uploadRemainReplay(replay *RemainReplay) error {
	replayAbsGzPath := replay.AbsFilePath
	if !isGzipFile(replayAbsGzPath) {
		dirPath := filepath.Dir(replay.AbsFilePath)
		replayAbsGzPath = filepath.Join(dirPath, replay.GetGzFilename())
		if err := modelCommon.CompressToGzipFile(replay.AbsFilePath, replayAbsGzPath); err != nil {
			return fmt.Errorf("uploader service compress gzip file %s: %s", replay.AbsFilePath, err)
		}
		defer os.Remove(replayAbsGzPath)
	}
	replayBackend := u.getReplayBackend()
	return replayBackend.Upload(replayAbsGzPath, replay.TargetPath())
}

func scanRemainReplays(apiClient *service.JMService, replayDir string) map[string]RemainReplay {
	allRemainReplays := make(map[string]RemainReplay)
	_ = filepath.Walk(replayDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		var (
			sid        string
			targetDate string
			version    model.ReplayVersion
			ok         bool
		)
		if sid, ok = ParseReplaySessionID(info.Name()); !ok {
			return nil
		}
		if version, ok = ParseReplayVersion(info.Name()); !ok {
			version = model.Version2
		}
		finishedTime := modelCommon.NewUTCTime(info.ModTime())
		finishedSession, err2 := apiClient.SessionFinished(sid, finishedTime)
		if err2 != nil {
			logger.Errorf("Uploader service  mark session %s finished failed: %s", sid, err2)
			return nil
		}
		targetDate = finishedSession.DateStart.UTC().Format("2006-01-02")
		allRemainReplays[path] = RemainReplay{
			Id:          sid,
			Version:     version,
			TargetDate:  targetDate,
			AbsFilePath: path,
			IsGzip:      isGzipFile(info.Name()),
		}
		return nil
	})
	return allRemainReplays
}

func (u *UploaderService) Stop() {
	u.stopOnce.Do(func() {
		close(u.closed)
		done := make(chan struct{})
		go func() {
			u.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
			logger.Info("Uploader service stop")
		case <-time.After(5 * time.Second):
			close(u.expired)
			logger.Warn("Uploader shutdown timed out")
		}
	})
}

func HaveFile(src string) bool {
	info, err := os.Stat(src)
	return err == nil && !info.IsDir()
}

func isGzipFile(src string) bool {
	return strings.HasSuffix(src, model.SuffixGz)
}

type RemainReplayResult struct {
	SuccessFiles []string
	FailureFiles []string
	FailureErrs  []string
}

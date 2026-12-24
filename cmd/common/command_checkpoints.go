package common

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"

	"github.com/jumpserver/koko/sdk-go/common"
	"github.com/jumpserver/koko/sdk-go/service"
	"github.com/jumpserver/wisp/pkg/logger"
)

// Each UUID file contains only the last confirmed total for one session.
type commandCheckpoints struct {
	dir     string
	pending atomic.Bool
}

func newCommandCheckpoints(dataDir string) *commandCheckpoints {
	if dataDir == "" {
		return nil
	}
	c := &commandCheckpoints{dir: filepath.Join(dataDir, "command-counts")}
	pending := filepath.Join(c.dir, "pending")
	if err := os.MkdirAll(pending, 0700); err != nil {
		logger.Errorf("Create command count directory: %v", err)
		return nil
	}
	// Before accepting sessions, isolate old files so retries never scan live counts.
	visitCommandCounts(c.dir, func(sid, path string) bool {
		c.stage(path)
		return true
	})
	c.pending.Store(true)
	return c
}

// The last pending write can finish after eviction from the recent-session ring.
// Called with fileMu held, once all accepted uploads have settled.
func (c *CommandCount) stageOverflow() {
	if c.overflow != nil && c.path != "" && c.dirty.Load() && c.pending.Load() == 0 {
		c.overflow.stage(c.path)
	}
}

func (c *commandCheckpoints) stage(path string) {
	if err := os.Rename(path, filepath.Join(c.dir, "pending", filepath.Base(path))); err != nil {
		logger.Errorf("Stage command count: %v", err)
		return
	}
	c.pending.Store(true)
}

func (c *commandCheckpoints) path(sid string) string {
	if c == nil || !common.IsUUID(sid) {
		return ""
	}
	return filepath.Join(c.dir, sid)
}

func saveCommandCount(path string, amount int64) {
	if path == "" {
		return
	}
	tmp := path + ".tmp"
	err := os.WriteFile(tmp, []byte(strconv.FormatInt(amount, 10)), 0600)
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		logger.Errorf("Save command count: %v", err)
	}
}

func clearCommandCount(path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Errorf("Remove command count: %v", err)
	}
}

// A count-only PATCH never reopens a session or changes its end time.
func (c *commandCheckpoints) recover(client *service.JMService, budget int) (unavailable bool) {
	if c == nil || !c.pending.Swap(false) {
		return false
	}
	ok := visitCommandCounts(filepath.Join(c.dir, "pending"), func(sid, path string) bool {
		data, err := os.ReadFile(path)
		if err != nil {
			logger.Errorf("Read command count: %v", err)
			c.pending.Store(true)
			return true
		}
		amount, err := strconv.ParseInt(string(data), 10, 64)
		if err != nil || amount < 0 {
			return true
		}
		budget--
		_, resp, err := client.ReportSessionCommandAmount(sid, amount, nil)
		if err == nil {
			clearCommandCount(path)
			return budget > 0
		}
		logger.Errorf("Recover session %s command count: %v", sid, err)
		if retryCommandReport(resp) {
			unavailable = true
			// A bad acknowledgement for one session must not block the others.
			return resp != nil && resp.StatusCode < 400 && budget > 0
		} else if err := os.Rename(path, c.path(sid)); err != nil {
			// Leave a rejected count for the next startup, outside heartbeat retries.
			logger.Errorf("Retain rejected command count: %v", err)
		}
		return budget > 0
	})
	if !ok || unavailable {
		c.pending.Store(true)
	}
	return unavailable
}

// A success status without a valid SDK acknowledgement also needs a retry.
func retryCommandReport(resp *http.Response) bool {
	return resp == nil || resp.StatusCode < 400 || resp.StatusCode >= 500 ||
		resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests
}

func visitCommandCounts(dir string, visit func(sid, path string) bool) bool {
	files, err := os.Open(dir)
	if err != nil {
		logger.Errorf("Open command counts: %v", err)
		return false
	}
	defer files.Close()
	for {
		entries, err := files.ReadDir(64)
		if errors.Is(err, io.EOF) {
			return true
		}
		if err != nil {
			logger.Errorf("Read command counts: %v", err)
			return false
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() || !common.IsUUID(entry.Name()) {
				continue
			}
			if info, err := entry.Info(); err == nil && info.Size() <= 20 {
				if !visit(entry.Name(), filepath.Join(dir, entry.Name())) {
					return false
				}
			}
		}
	}
}

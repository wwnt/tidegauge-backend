package lifecycle

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

const defaultHeartbeatInterval = 30 * time.Second

// StartHeartbeat maintains a liveness timestamp file at path. If the file
// already exists at startup, the previous run did not exit cleanly and
// onAborted is invoked with the recorded timestamp (or zero time if empty or
// unreadable). The file is updated periodically until lc shuts down and is
// closed and removed in phase 3 after the writer goroutine exits.
func StartHeartbeat(lc *Lifecycle, path string, interval time.Duration, onAborted func(time.Time)) error {
	if interval <= 0 {
		interval = defaultHeartbeatInterval
	}

	var f *os.File
	var err error
	if f, err = os.OpenFile(path, os.O_RDWR, 0); err == nil {
		b, readErr := io.ReadAll(f)
		if readErr != nil {
			_ = f.Close()
			return readErr
		}
		// 文件是先创建再写入时间戳的：首次写入前断电或磁盘写满都会留下空文件。
		// 时间戳只用于异常退出提示，读不出来就按"时间未知"继续启动，不能阻塞服务恢复。
		ts, parseErr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		if parseErr != nil {
			slog.Warn("Previous heartbeat file is unreadable; aborted at unknown time", "path", path, "error", parseErr)
			if onAborted != nil {
				onAborted(time.Time{})
			}
		} else if onAborted != nil {
			onAborted(time.Unix(ts, 0))
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		if f, err = os.Create(path); err != nil {
			return err
		}
	} else {
		return err
	}

	if err := writeHeartbeat(f); err != nil {
		_ = f.Close()
		return err
	}

	lc.Go("heartbeat", func(ctx context.Context) {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := writeHeartbeat(f); err != nil {
					slog.Warn("Failed to update heartbeat file", "path", path, "error", err)
					return
				}
			}
		}
	})

	lc.OnCleanup("heartbeat-file", func(context.Context) error {
		closeErr := f.Close()
		rmErr := os.Remove(path)
		if errors.Is(rmErr, fs.ErrNotExist) {
			rmErr = nil
		}
		return errors.Join(closeErr, rmErr)
	})

	return nil
}

func writeHeartbeat(f *os.File) error {
	data := []byte(strconv.FormatInt(time.Now().Unix(), 10))
	if err := f.Truncate(0); err != nil {
		return err
	}
	_, err := f.WriteAt(data, 0)
	return err
}

package controller

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"tide/tide_client/db"
	"tide/tide_client/global"
)

const minDiskThreshold = 128 * 1024 * 1024

func CheckFtpConfig(ftp global.Ftp) (bool, error) {
	if ftp.Path == "" && ftp.HoldDays == 0 {
		return false, nil
	}
	if ftp.HoldDays < 3 {
		return false, fmt.Errorf("holdDays must >= 3")
	}
	return true, nil
}

// scheduleRemoveOutdatedData schedules retention cleanup on startup and once daily.
func scheduleRemoveOutdatedData() {
	if global.Config.Db.HoldDays < 1 {
		slog.Error("Invalid config: db.hold_days must be >= 1", "hold_days", global.Config.Db.HoldDays)
		os.Exit(1)
	}

	var ftps = []global.Ftp{global.Config.Cameras.Ftp, global.Config.Gnss.Ftp}
	var validFtps []global.Ftp
	for _, ftp := range ftps {
		ok, err := CheckFtpConfig(ftp)
		if err != nil {
			slog.Error("FTP config check failed", "error", err)
			os.Exit(1)
		} else if ok {
			validFtps = append(validFtps, ftp)
		}
	}

	dbDir, dbDirOk := db.PathFromDSN(global.Config.Db.Dsn)
	if !dbDirOk {
		slog.Warn("Database directory unknown, free-space check for data.db is disabled", "dsn", global.Config.Db.Dsn)
	}

	removeOutdatedDataJob := func() {
		for _, ftp := range validFtps {
			cleanDir(ftp.Path, 1, 0, time.Now().Add(-time.Duration(ftp.HoldDays)*24*time.Hour))
		}
		for _, ftp := range validFtps {
			if avail, err := CheckDiskSpace(ftp.Path); err != nil {
				slog.Error("Failed to check disk space", "path", ftp.Path, "error", err)
				os.Exit(1)
			} else if avail < minDiskThreshold {
				slog.Error("Insufficient disk space",
					"path", ftp.Path,
					"available_mb", avail/(1024*1024),
					"threshold_mb", minDiskThreshold/(1024*1024))
				os.Exit(1)
			}
		}
		var dbAvailMB uint64
		if dbDirOk {
			avail, err := CheckDiskSpace(dbDir)
			if err != nil {
				slog.Error("Failed to check disk space", "path", dbDir, "error", err)
				os.Exit(1)
			}
			dbAvailMB = avail / (1024 * 1024)
			if avail < minDiskThreshold {
				slog.Error("Insufficient disk space",
					"path", dbDir,
					"available_mb", dbAvailMB,
					"threshold_mb", minDiskThreshold/(1024*1024))
				os.Exit(1)
			}
		}
		cutoffMs := time.Now().Add(-time.Duration(global.Config.Db.HoldDays) * 24 * time.Hour).UnixMilli()
		delData, delStatus, err := db.CleanOutdated(cutoffMs)
		if err != nil {
			slog.Error("Failed to clean outdated database data", "error", err)
		} else {
			slog.Info("Database cleanup completed",
				"deleted_data", delData,
				"deleted_status", delStatus,
				"hold_days", global.Config.Db.HoldDays,
				"disk_avail_mb", dbAvailMB,
			)
		}
	}
	removeOutdatedDataJob()
	if _, err := global.CronJob.AddFunc("@daily", removeOutdatedDataJob); err != nil {
		slog.Error("Failed to add cleanup cron job", "error", err)
		os.Exit(1)
	}
}

func cleanDir(parentPath string, maxDepth int, currentDepth int, cutoffTime time.Time) {
	entries, err := os.ReadDir(parentPath)
	if err != nil {
		slog.Error("Failed to read directory", "path", parentPath, "error", err)
		return
	}

	for _, entry := range entries {
		fullPath := filepath.Join(parentPath, entry.Name())

		if entry.IsDir() {
			cleanDir(fullPath, maxDepth, currentDepth+1, cutoffTime)
		} else {
			fileInfo, err := entry.Info()
			if err != nil {
				slog.Error("Failed to get file info", "path", fullPath, "error", err)
				continue
			}
			if fileInfo.ModTime().Before(cutoffTime) {
				if err = os.Remove(fullPath); err != nil {
					slog.Error("Failed to delete file", "path", fullPath, "error", err)
				} else {
					slog.Info("Deleted expired file", "path", fullPath)
				}
			}
		}
	}
	if currentDepth > maxDepth {
		isEmpty, err := isDirEmpty(parentPath)
		if err != nil {
			slog.Error("Failed to check if directory is empty", "path", parentPath, "error", err)
		} else if isEmpty {
			if err = os.Remove(parentPath); err != nil {
				slog.Error("Failed to delete empty directory", "path", parentPath, "error", err)
			} else {
				slog.Info("Deleted empty directory", "path", parentPath)
			}
		}
	}
}

func isDirEmpty(dirPath string) (bool, error) {
	f, err := os.Open(dirPath)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	_, err = f.Readdirnames(1)
	if err == io.EOF {
		return true, nil
	}
	return false, err
}

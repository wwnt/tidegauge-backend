package controller

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"tide/pkg/project"
	"tide/tide_client/global"
	"tide/tide_client/gnss"
)

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func startGnssSync() {
	rc := global.Config.Gnss.Receiver
	if strings.TrimSpace(rc.URL) == "" {
		return
	}

	uploadRinex := true
	if rc.UploadRinex != nil {
		uploadRinex = *rc.UploadRinex
	}

	syncer, err := gnss.NewSyncer(gnss.Config{
		ReceiverURL:       rc.URL,
		Username:          rc.Username,
		Password:          rc.Password,
		Session:           rc.Session,
		RinexVersion:      rc.RinexVersion,
		UploadRinex:       uploadRinex,
		UploadBaseURL:     firstNonEmpty(rc.UploadURL, global.Config.Server),
		StationIdentifier: firstNonEmpty(rc.StationIdentifier, global.Config.Identifier),
		UploadToken:       firstNonEmpty(rc.UploadToken, global.Config.Token),
		PollInterval:      time.Duration(rc.PollIntervalSec) * time.Second,
		LookbackDays:      rc.LookbackDays,
	}, slog.Default())
	if err != nil {
		// Log configuration errors without aborting tide sensor sampling.
		slog.Error("GNSS HTTP sync disabled due to invalid configuration", "error", err)
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	project.RegisterReleaseFunc(cancel)
	go syncer.Run(ctx)
}

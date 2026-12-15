package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"time"

	"tide/internal/common"
	"tide/internal/lifecycle"
	"tide/tide_server/db"
	"tide/tide_server/global"

	"github.com/google/uuid"
	"github.com/hashicorp/yamux"
)

func startV1StationReceiver(lc *lifecycle.Lifecycle) {
	if global.Config.Tide.Listen == "" {
		return
	}
	ln, err := net.Listen("tcp", global.Config.Tide.Listen)
	if err != nil {
		slog.Error("Failed to start tide data receiver", "listen", global.Config.Tide.Listen, "error", err)
		os.Exit(1)
	}
	lc.OnStop("v1-station-receiver", func(context.Context) error {
		closeErr := ln.Close()
		recvConnections.Range(func(_, val any) bool {
			if sess, ok := val.(*yamux.Session); ok {
				_ = sess.Close()
			}
			return true
		})
		return closeErr
	})
	lc.Go("v1-station-accept", func(context.Context) {
		for {
			conn, err := ln.Accept()
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return
				}
				continue
			}
			lc.Go("v1-station-conn", func(context.Context) {
				handleStationConn(conn)
			})
		}
	})
}

func handleStationConn(conn net.Conn) {
	defer func() {
		if err := recover(); err != nil {
			slog.Error("Station connection panic", "remote", conn.RemoteAddr().String(), "error", err)
		}
		_ = conn.Close()
	}()
	cnf := yamux.DefaultConfig()
	cnf.KeepAliveInterval = 100 * time.Second
	cnf.ConnectionWriteTimeout = 30 * time.Second
	cnf.LogOutput = io.Discard
	session, err := yamux.Server(conn, cnf)
	if err != nil {
		return
	}
	defer func() { _ = session.Close() }()

	stream, err := session.Open()
	if err != nil {
		return
	}
	defer func() { _ = stream.Close() }()
	handleStationConnStream1(stream, session)
}

func handleStationConnStream1(conn net.Conn, session *yamux.Session) {
	var err error
	decoder := json.NewDecoder(conn)
	encoder := json.NewEncoder(conn)

	var info common.StationInfoStruct
	if err = decoder.Decode(&info); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), "use of closed network connection") {
			return
		}
		slog.Debug("Rejected station connection before station info", "remote", conn.RemoteAddr().String(), "error", err)
		return
	}
	if info.Identifier == "" {
		return
	}
	if len(info.Devices) == 0 {
		slog.Debug("Rejected station info with empty devices", "identifier", info.Identifier, "remote", conn.RemoteAddr().String())
		return
	}
	defer func() {
		slog.Info("Station connection closed", "identifier", info.Identifier, "remote", conn.RemoteAddr().String())
	}()
	stationId, err := db.GetLocalStationIdByIdentifier(info.Identifier)
	if err != nil {
		slog.Info("Station not created", "identifier", info.Identifier, "remote", conn.RemoteAddr().String())
		return
	}
	slog.Debug("Station connected", "identifier", info.Identifier, "remote", conn.RemoteAddr().String())

	if _, loaded := recvConnections.LoadOrStore(stationId, session); loaded {
		slog.Warn("Repeated station identifier detected", "identifier", info.Identifier, "remote", conn.RemoteAddr().String())
		return
	}

	defer func() {
		updateStationStatusAndBroadcast(stationId, info.Identifier, common.Disconnected)
		recvConnections.Delete(stationId)
	}()
	if !updateStationStatusAndBroadcast(stationId, info.Identifier, common.Normal) {
		return
	}

	if err = db.EditStationNotSync(stationId, conn.RemoteAddr().String()); err != nil {
		slog.Error("Failed to edit station IP address", "station_id", stationId, "error", err)
		return
	}

	if ok, changed := SyncStationInfo(stationId, info); !ok {
		return
	} else if changed {
		bumpConfigAndNotify()
	}

	if !WriteItemsLatest(encoder, stationId, info.Devices) {
		return
	}
	if !WriteLatestStatusLogRowId(encoder, stationId) {
		return
	}
	if !ReadMissData(decoder, stationId) {
		return
	}
	if !ReadMissStatusLogs(decoder, stationId) {
		return
	}

	identifiers := map[uuid.UUID]string{stationId: info.Identifier}

	for {
		var msg common.ReceiveMsgStruct
		if err = decoder.Decode(&msg); err != nil {
			if !strings.Contains(err.Error(), "use of closed network connection") {
				slog.Debug("Station connection decode error", "error", err)
			}
			break
		}
		switch msg.Type {
		case common.MsgData, common.MsgGpioData:
			var body common.ItemNameDataTimeStruct
			if err = json.Unmarshal(msg.Body, &body); err != nil {
				slog.Error("Failed to unmarshal data message", "error", err)
				return
			}
			res, err := db.Ingest([]db.IngestPoint{{
				StationID:  stationId,
				ItemName:   body.ItemName,
				RecordedAt: body.Millisecond.ToTime(),
				Value:      body.Value,
				IsGPIO:     msg.Type == common.MsgGpioData,
			}}, nil, nil, nil)
			if err != nil {
				slog.Error("Failed to save data history", "item_name", body.ItemName, "error", err)
				return
			}
			publishIngestResult(res, identifiers, ingestPublishOpts{Delayed: true})
		case common.MsgRpiStatus:
			var body common.RpiStatusTimeStruct
			if err = json.Unmarshal(msg.Body, &body); err != nil {
				slog.Error("Failed to unmarshal RPI status message", "error", err)
				return
			}
			res, err := db.Ingest([]db.IngestPoint{{
				StationID:  stationId,
				ItemName:   "rpi_cpu_temp",
				RecordedAt: body.Millisecond.ToTime(),
				Value:      body.CpuTemp,
			}}, nil, nil, nil)
			if err != nil {
				slog.Error("Failed to save RPI status", "station_id", stationId, "error", err)
			} else if feedNotifier != nil && len(res.DataPoints) > 0 {
				feedNotifier.Notify()
			}
		case common.MsgItemStatus:
			var body common.RowIdItemStatusStruct
			if err = json.Unmarshal(msg.Body, &body); err != nil {
				slog.Error("Failed to unmarshal item status message", "error", err)
				return
			}
			saveAndUpdateItemStatus(stationId, info.Identifier, body)
		default:
		}
	}
}

func saveAndUpdateItemStatus(stationId uuid.UUID, identifier string, statusLog common.RowIdItemStatusStruct) {
	slog.Debug("Updating item status",
		"identifier", identifier,
		"row_id", statusLog.RowId,
		"item_name", statusLog.ItemName,
		"status", statusLog.Status,
		"changed_at", statusLog.ChangedAt.ToTime(),
	)
	res, err := db.Ingest(nil, []db.IngestStatusEvent{{
		StationID: stationId,
		ItemName:  statusLog.ItemName,
		ChangedAt: statusLog.ChangedAt.ToTime(),
		Status:    statusLog.Status,
	}}, nil, nil)
	if err != nil {
		slog.Error("Failed to update and save status log", "item_name", statusLog.ItemName, "error", err)
		return
	}
	publishIngestResult(res, map[uuid.UUID]string{stationId: identifier}, ingestPublishOpts{})
}

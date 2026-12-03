package common

import (
	"encoding/json"
	"tide/internal/custype"

	"github.com/google/uuid"
)

type Status = string
type MsgType = uint8
type StringMsecMap = map[string]custype.UnixMs
type StringMapMap = map[string]map[string]string // map[deviceName]map[itemType]itemName
type UUIDStringsMap = map[uuid.UUID][]string

type StationInfoStruct struct {
	Identifier string       `json:"identifier"`
	Devices    StringMapMap `json:"devices"`
	Cameras    []string     `json:"cameras"`
}

type SendMsgStruct struct {
	Type MsgType `json:"type"`
	Body any     `json:"body"`
}

type ReceiveMsgStruct struct {
	Type MsgType         `json:"type"`
	Body json.RawMessage `json:"body"`
}

type RpiStatusStruct struct {
	CpuTemp float64 `json:"cpu_temp"`
}

type RpiStatusTimeStruct struct {
	RpiStatusStruct
	Millisecond custype.UnixMs `json:"msec"`
}

type DataTimeStruct struct {
	Value       float64        `json:"val"`
	Millisecond custype.UnixMs `json:"msec"`
}

type ItemNameDataTimeStruct struct {
	ItemName string `json:"item_name"`
	DataTimeStruct
}

type StatusChangeStruct struct {
	Status    Status         `json:"status"`
	ChangedAt custype.UnixMs `json:"changed_at"`
}

// StationStatusStruct is used for station status change msg
type StationStatusStruct struct {
	StationId  uuid.UUID `json:"station_id"`
	Identifier string    `json:"identifier"`
	StatusChangeStruct
}

// ItemStatusStruct is used for item status change msg
type ItemStatusStruct struct {
	ItemName string `json:"item_name"`
	StatusChangeStruct
}

type StationIdItemStatusStruct struct {
	StationId uuid.UUID `json:"station_id"`
	ItemStatusStruct
}

type RowIdItemStatusStruct struct {
	RowId int64 `json:"row_id"`
	ItemStatusStruct
}

type FullItemStatusStruct struct {
	StationId  uuid.UUID `json:"station_id"`
	Identifier string    `json:"identifier"`
	RowIdItemStatusStruct
}

type StationItemStruct struct {
	StationId uuid.UUID `json:"station_id"`
	ItemName  string    `json:"item_name"`
}

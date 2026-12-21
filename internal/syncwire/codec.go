package syncwire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/google/uuid"
)

const (
	batchCodecVersion byte = 2
	relayCodecVersion byte = 2

	hasMoreFlagData   byte = 1 << 0
	hasMoreFlagStatus byte = 1 << 1
	hasMoreFlagMask   byte = hasMoreFlagData | hasMoreFlagStatus

	backfillFlagHasMore       byte = 1 << 0
	backfillFlagHasNextCursor byte = 1 << 1
	backfillFlagMask          byte = backfillFlagHasMore | backfillFlagHasNextCursor
)

// DataColumn stores readings for one item (and one station when relayed) in columnar form.
// Timestamps and Values must have the same length and timestamps should be sorted ascending
// for best delta-varint compactness.
type DataColumn struct {
	StationID  uuid.UUID
	ItemName   string
	Timestamps []int64
	Values     []float64
}

// StatusEvent represents an edge-triggered station or item status transition.
// ItemName == "" denotes a station-level status event.
type StatusEvent struct {
	StationID uuid.UUID
	ItemName  string
	ChangedAt int64
	Status    string
	Detail    string
}

// Batch is the station-to-server push payload carrying up to one batch of data and status events.
type Batch struct {
	DataMaxSeq    int64
	StatusMaxSeq  int64
	DataHasMore   bool
	StatusHasMore bool
	Columns       []DataColumn
	StatusEvents  []StatusEvent
}

// Empty reports whether the batch contains neither data points nor status events.
func (b Batch) Empty() bool {
	return len(b.Columns) == 0 && len(b.StatusEvents) == 0
}

// RelayFeed is the server-to-server incremental pull response for GET /relay/feed.
type RelayFeed struct {
	LogID         uuid.UUID
	ConfigVersion int64
	NextDataSeq   int64
	NextStatusSeq int64
	DataHasMore   bool
	StatusHasMore bool
	Columns       []DataColumn
	StatusEvents  []StatusEvent
}

// BackfillKind identifies which time-series log POST /relay/backfill paginates.
type BackfillKind string

const (
	BackfillKindStatus BackfillKind = "status"
	BackfillKindData   BackfillKind = "data"
)

// BackfillTarget identifies one station-level (ItemName == "") or item-level relay target.
type BackfillTarget struct {
	StationID uuid.UUID `json:"station_id"`
	ItemName  string    `json:"item_name"`
}

// RelayBackfillRequest is the JSON request body for POST /relay/backfill.
// When HasAfter is true, AfterMicro (and AfterSeq for status) resumes within Targets[0].
type RelayBackfillRequest struct {
	Kind       BackfillKind     `json:"kind"`
	Targets    []BackfillTarget `json:"targets"`
	HasAfter   bool             `json:"has_after,omitempty"`
	AfterMicro int64            `json:"after_micro,omitempty"`
	AfterSeq   int64            `json:"after_seq,omitempty"`
	Limit      int              `json:"limit,omitempty"`
}

// RelayBackfill is the binary response for POST /relay/backfill.
// CompletedCount indicates how many leading Targets from the request are completely drained.
// When HasMore && HasNextCursor, the caller resumes Targets[CompletedCount] using
// (NextAfterMicro, NextAfterSeq); when HasMore && !HasNextCursor, Targets[CompletedCount]
// starts fresh from the beginning.
type RelayBackfill struct {
	LogID          uuid.UUID
	CompletedCount int
	HasMore        bool
	HasNextCursor  bool
	NextAfterMicro int64
	NextAfterSeq   int64
	Columns        []DataColumn
	StatusEvents   []StatusEvent
}

func encodeHasMoreFlags(dataHasMore, statusHasMore bool) byte {
	var flags byte
	if dataHasMore {
		flags |= hasMoreFlagData
	}
	if statusHasMore {
		flags |= hasMoreFlagStatus
	}
	return flags
}

func decodeHasMoreFlags(flags byte) (dataHasMore, statusHasMore bool, err error) {
	if flags&^hasMoreFlagMask != 0 {
		return false, false, fmt.Errorf("invalid has_more flags byte: %d", flags)
	}
	return flags&hasMoreFlagData != 0, flags&hasMoreFlagStatus != 0, nil
}

// EncodeBatch serializes a station batch in compact binary columnar format.
func EncodeBatch(b Batch) ([]byte, error) {
	buf := make([]byte, 0, 256)
	buf = append(buf, batchCodecVersion)
	buf = append(buf, encodeHasMoreFlags(b.DataHasMore, b.StatusHasMore))
	buf = binary.AppendVarint(buf, b.DataMaxSeq)
	buf = binary.AppendVarint(buf, b.StatusMaxSeq)

	var err error
	buf, err = appendColumns(buf, b.Columns, false)
	if err != nil {
		return nil, err
	}
	buf, err = appendStatusEvents(buf, b.StatusEvents, false)
	if err != nil {
		return nil, err
	}
	return buf, nil
}

// DecodeBatch decodes a binary payload produced by EncodeBatch.
func DecodeBatch(raw []byte) (Batch, error) {
	r := byteReader(raw)
	ver, err := r.readByte()
	if err != nil {
		return Batch{}, err
	}
	if ver != batchCodecVersion {
		return Batch{}, fmt.Errorf("unsupported batch version: %d", ver)
	}

	var b Batch
	flags, err := r.readByte()
	if err != nil {
		return Batch{}, err
	}
	if b.DataHasMore, b.StatusHasMore, err = decodeHasMoreFlags(flags); err != nil {
		return Batch{}, err
	}
	if b.DataMaxSeq, err = r.readVarint(); err != nil {
		return Batch{}, err
	}
	if b.StatusMaxSeq, err = r.readVarint(); err != nil {
		return Batch{}, err
	}
	if b.Columns, err = readColumns(&r, false); err != nil {
		return Batch{}, err
	}
	if b.StatusEvents, err = readStatusEvents(&r, false); err != nil {
		return Batch{}, err
	}
	if len(r) != 0 {
		return Batch{}, fmt.Errorf("trailing bytes in batch: %d", len(r))
	}
	return b, nil
}

// EncodeRelayFeed serializes a relay feed response in compact binary columnar format.
func EncodeRelayFeed(f RelayFeed) ([]byte, error) {
	buf := make([]byte, 0, 256)
	buf = append(buf, relayCodecVersion)
	buf = append(buf, f.LogID[:]...)
	buf = binary.AppendVarint(buf, f.ConfigVersion)
	buf = binary.AppendVarint(buf, f.NextDataSeq)
	buf = binary.AppendVarint(buf, f.NextStatusSeq)
	buf = append(buf, encodeHasMoreFlags(f.DataHasMore, f.StatusHasMore))

	var err error
	buf, err = appendColumns(buf, f.Columns, true)
	if err != nil {
		return nil, err
	}
	buf, err = appendStatusEvents(buf, f.StatusEvents, true)
	if err != nil {
		return nil, err
	}
	return buf, nil
}

// DecodeRelayFeed decodes a binary payload produced by EncodeRelayFeed.
func DecodeRelayFeed(raw []byte) (RelayFeed, error) {
	r := byteReader(raw)
	ver, err := r.readByte()
	if err != nil {
		return RelayFeed{}, err
	}
	if ver != relayCodecVersion {
		return RelayFeed{}, fmt.Errorf("unsupported relay feed version: %d", ver)
	}

	var f RelayFeed
	if f.LogID, err = r.readUUID(); err != nil {
		return RelayFeed{}, err
	}
	if f.ConfigVersion, err = r.readVarint(); err != nil {
		return RelayFeed{}, err
	}
	if f.NextDataSeq, err = r.readVarint(); err != nil {
		return RelayFeed{}, err
	}
	if f.NextStatusSeq, err = r.readVarint(); err != nil {
		return RelayFeed{}, err
	}
	flags, err := r.readByte()
	if err != nil {
		return RelayFeed{}, err
	}
	if f.DataHasMore, f.StatusHasMore, err = decodeHasMoreFlags(flags); err != nil {
		return RelayFeed{}, err
	}

	if f.Columns, err = readColumns(&r, true); err != nil {
		return RelayFeed{}, err
	}
	if f.StatusEvents, err = readStatusEvents(&r, true); err != nil {
		return RelayFeed{}, err
	}
	if len(r) != 0 {
		return RelayFeed{}, fmt.Errorf("trailing bytes in relay feed: %d", len(r))
	}
	return f, nil
}

func encodeBackfillFlags(hasMore, hasNextCursor bool) byte {
	var flags byte
	if hasMore {
		flags |= backfillFlagHasMore
	}
	if hasNextCursor {
		flags |= backfillFlagHasNextCursor
	}
	return flags
}

func decodeBackfillFlags(flags byte) (hasMore, hasNextCursor bool, err error) {
	if flags&^backfillFlagMask != 0 {
		return false, false, fmt.Errorf("invalid backfill flags byte: %d", flags)
	}
	return flags&backfillFlagHasMore != 0, flags&backfillFlagHasNextCursor != 0, nil
}

// EncodeRelayBackfill serializes a scoped relay backfill page in compact binary columnar format.
func EncodeRelayBackfill(f RelayBackfill) ([]byte, error) {
	if f.CompletedCount < 0 {
		return nil, fmt.Errorf("negative completed_count in relay backfill: %d", f.CompletedCount)
	}
	buf := make([]byte, 0, 256)
	buf = append(buf, relayCodecVersion)
	buf = append(buf, f.LogID[:]...)
	buf = append(buf, encodeBackfillFlags(f.HasMore, f.HasNextCursor))
	buf = binary.AppendUvarint(buf, uint64(f.CompletedCount))
	buf = binary.AppendVarint(buf, f.NextAfterMicro)
	buf = binary.AppendVarint(buf, f.NextAfterSeq)

	var err error
	buf, err = appendColumns(buf, f.Columns, true)
	if err != nil {
		return nil, err
	}
	buf, err = appendStatusEvents(buf, f.StatusEvents, true)
	if err != nil {
		return nil, err
	}
	return buf, nil
}

// DecodeRelayBackfill decodes a binary payload produced by EncodeRelayBackfill.
func DecodeRelayBackfill(raw []byte) (RelayBackfill, error) {
	r := byteReader(raw)
	ver, err := r.readByte()
	if err != nil {
		return RelayBackfill{}, err
	}
	if ver != relayCodecVersion {
		return RelayBackfill{}, fmt.Errorf("unsupported relay backfill version: %d", ver)
	}

	var f RelayBackfill
	if f.LogID, err = r.readUUID(); err != nil {
		return RelayBackfill{}, err
	}
	flags, err := r.readByte()
	if err != nil {
		return RelayBackfill{}, err
	}
	if f.HasMore, f.HasNextCursor, err = decodeBackfillFlags(flags); err != nil {
		return RelayBackfill{}, err
	}
	completed, err := r.readUvarint()
	if err != nil {
		return RelayBackfill{}, err
	}
	if completed > math.MaxInt32 {
		return RelayBackfill{}, fmt.Errorf("completed_count out of range: %d", completed)
	}
	f.CompletedCount = int(completed)
	if f.NextAfterMicro, err = r.readVarint(); err != nil {
		return RelayBackfill{}, err
	}
	if f.NextAfterSeq, err = r.readVarint(); err != nil {
		return RelayBackfill{}, err
	}
	if f.Columns, err = readColumns(&r, true); err != nil {
		return RelayBackfill{}, err
	}
	if f.StatusEvents, err = readStatusEvents(&r, true); err != nil {
		return RelayBackfill{}, err
	}
	if len(r) != 0 {
		return RelayBackfill{}, fmt.Errorf("trailing bytes in relay backfill: %d", len(r))
	}
	return f, nil
}

func appendColumns(buf []byte, cols []DataColumn, withStation bool) ([]byte, error) {
	buf = binary.AppendUvarint(buf, uint64(len(cols)))
	for _, col := range cols {
		if col.ItemName == "" {
			return nil, errors.New("empty item name in data column")
		}
		if len(col.Timestamps) != len(col.Values) {
			return nil, fmt.Errorf("mismatched timestamps (%d) and values (%d) for item %q", len(col.Timestamps), len(col.Values), col.ItemName)
		}
		if withStation {
			buf = append(buf, col.StationID[:]...)
		}
		buf = appendString(buf, col.ItemName)
		buf = binary.AppendUvarint(buf, uint64(len(col.Timestamps)))
		if len(col.Timestamps) == 0 {
			continue
		}
		prevTS := col.Timestamps[0]
		buf = binary.AppendVarint(buf, prevTS)
		for _, ts := range col.Timestamps[1:] {
			buf = binary.AppendVarint(buf, ts-prevTS)
			prevTS = ts
		}
		for _, val := range col.Values {
			buf = binary.LittleEndian.AppendUint64(buf, math.Float64bits(val))
		}
	}
	return buf, nil
}

func readColumns(r *byteReader, withStation bool) ([]DataColumn, error) {
	count, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	const minColumnBytes = 2
	if count > uint64(len(*r)/minColumnBytes) {
		return nil, errors.New("column count exceeds remaining payload")
	}
	cols := make([]DataColumn, count)
	for i := range cols {
		if withStation {
			if cols[i].StationID, err = r.readUUID(); err != nil {
				return nil, err
			}
		}
		if cols[i].ItemName, err = r.readString(); err != nil {
			return nil, err
		}
		if cols[i].ItemName == "" {
			return nil, errors.New("empty item name in encoded column")
		}
		nPts, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if nPts == 0 {
			continue
		}
		// Each point uses at least 1 varint byte (timestamp) + 8 float64 bytes.
		if nPts > uint64(len(*r)/9) {
			return nil, errors.New("point count exceeds remaining payload")
		}
		ts := make([]int64, nPts)
		vals := make([]float64, nPts)
		first, err := r.readVarint()
		if err != nil {
			return nil, err
		}
		ts[0] = first
		for j := uint64(1); j < nPts; j++ {
			delta, err := r.readVarint()
			if err != nil {
				return nil, err
			}
			ts[j] = ts[j-1] + delta
		}
		for j := range vals {
			bits, err := r.readUint64LE()
			if err != nil {
				return nil, err
			}
			vals[j] = math.Float64frombits(bits)
		}
		cols[i].Timestamps = ts
		cols[i].Values = vals
	}
	return cols, nil
}

func appendStatusEvents(buf []byte, events []StatusEvent, withStation bool) ([]byte, error) {
	buf = binary.AppendUvarint(buf, uint64(len(events)))
	for _, ev := range events {
		if ev.Status == "" {
			return nil, errors.New("empty status in status event")
		}
		if withStation {
			buf = append(buf, ev.StationID[:]...)
		}
		buf = appendString(buf, ev.ItemName)
		buf = binary.AppendVarint(buf, ev.ChangedAt)
		buf = appendString(buf, ev.Status)
		buf = appendString(buf, ev.Detail)
	}
	return buf, nil
}

func readStatusEvents(r *byteReader, withStation bool) ([]StatusEvent, error) {
	count, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	const minEventBytes = 4
	if count > uint64(len(*r)/minEventBytes) {
		return nil, errors.New("status event count exceeds remaining payload")
	}
	events := make([]StatusEvent, count)
	for i := range events {
		if withStation {
			if events[i].StationID, err = r.readUUID(); err != nil {
				return nil, err
			}
		}
		if events[i].ItemName, err = r.readString(); err != nil {
			return nil, err
		}
		if events[i].ChangedAt, err = r.readVarint(); err != nil {
			return nil, err
		}
		if events[i].Status, err = r.readString(); err != nil {
			return nil, err
		}
		if events[i].Status == "" {
			return nil, errors.New("empty status in encoded status event")
		}
		if events[i].Detail, err = r.readString(); err != nil {
			return nil, err
		}
	}
	return events, nil
}

func appendString(buf []byte, s string) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(s)))
	return append(buf, s...)
}

type byteReader []byte

func (r *byteReader) readByte() (byte, error) {
	if len(*r) < 1 {
		return 0, errors.New("unexpected end of payload")
	}
	b := (*r)[0]
	*r = (*r)[1:]
	return b, nil
}

func (r *byteReader) readUUID() (uuid.UUID, error) {
	if len(*r) < 16 {
		return uuid.Nil, errors.New("unexpected end of payload reading uuid")
	}
	var id uuid.UUID
	copy(id[:], (*r)[:16])
	*r = (*r)[16:]
	return id, nil
}

func (r *byteReader) readUvarint() (uint64, error) {
	v, n := binary.Uvarint(*r)
	if n <= 0 {
		return 0, errors.New("invalid uvarint in payload")
	}
	*r = (*r)[n:]
	return v, nil
}

func (r *byteReader) readVarint() (int64, error) {
	v, n := binary.Varint(*r)
	if n <= 0 {
		return 0, errors.New("invalid varint in payload")
	}
	*r = (*r)[n:]
	return v, nil
}

func (r *byteReader) readString() (string, error) {
	l, err := r.readUvarint()
	if err != nil {
		return "", err
	}
	if l > uint64(len(*r)) {
		return "", errors.New("string length exceeds remaining payload")
	}
	s := string((*r)[:l])
	*r = (*r)[l:]
	return s, nil
}

func (r *byteReader) readUint64LE() (uint64, error) {
	if len(*r) < 8 {
		return 0, errors.New("unexpected end of payload reading float64")
	}
	v := binary.LittleEndian.Uint64((*r)[:8])
	*r = (*r)[8:]
	return v, nil
}

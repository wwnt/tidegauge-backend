package syncwire

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestBatchRoundTrip(t *testing.T) {
	want := Batch{
		DataMaxSeq:    42,
		StatusMaxSeq:  7,
		DataHasMore:   true,
		StatusHasMore: false,
		Columns: []DataColumn{
			{
				ItemName:   "water_level",
				Timestamps: []int64{1764200000000, 1764200060000, 1764200030000, 1764200120000},
				Values:     []float64{2.315, -0.5, 0, 100.123456789},
			},
			{
				ItemName:   "wind_speed",
				Timestamps: []int64{1764200000000},
				Values:     []float64{5.2},
			},
		},
		StatusEvents: []StatusEvent{
			{ItemName: "water_level", ChangedAt: 1764200000000, Status: "Abnormal", Detail: "timeout"},
			{ItemName: "water_level", ChangedAt: 1764200120000, Status: "Normal", Detail: ""},
		},
	}

	raw, err := EncodeBatch(want)
	require.NoError(t, err)

	got, err := DecodeBatch(raw)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestBatchEmptyRoundTrip(t *testing.T) {
	want := Batch{DataMaxSeq: 10, StatusMaxSeq: 3}
	require.True(t, want.Empty())

	raw, err := EncodeBatch(want)
	require.NoError(t, err)

	got, err := DecodeBatch(raw)
	require.NoError(t, err)
	require.Empty(t, got.Columns)
	require.Empty(t, got.StatusEvents)
	require.Equal(t, int64(10), got.DataMaxSeq)
	require.Equal(t, int64(3), got.StatusMaxSeq)
}

func TestBatchCompactSize(t *testing.T) {
	// 500 1-minute samples across one column should encode cleanly under ~6 KiB (~11 bytes/point).
	const n = 500
	ts := make([]int64, n)
	vals := make([]float64, n)
	base := int64(1764200000000)
	for i := range n {
		ts[i] = base + int64(i)*60000
		vals[i] = 1.23 + float64(i)*0.01
	}
	raw, err := EncodeBatch(Batch{
		DataMaxSeq: n,
		Columns:    []DataColumn{{ItemName: "water_level", Timestamps: ts, Values: vals}},
	})
	require.NoError(t, err)
	require.Less(t, len(raw), n*12)
}

func TestRelayFeedRoundTrip(t *testing.T) {
	st1 := uuid.New()
	st2 := uuid.New()
	want := RelayFeed{
		LogID:         uuid.New(),
		ConfigVersion: 9,
		NextDataSeq:   1000,
		NextStatusSeq: 55,
		DataHasMore:   true,
		StatusHasMore: false,
		Columns: []DataColumn{
			{
				StationID:  st1,
				ItemName:   "air_temp",
				Timestamps: []int64{1700000000000, 1700000060000},
				Values:     []float64{21.5, 21.6},
			},
			{
				StationID:  st2,
				ItemName:   "rpi_cpu_temp",
				Timestamps: []int64{1700000005000},
				Values:     []float64{45.7},
			},
		},
		StatusEvents: []StatusEvent{
			{StationID: st1, ItemName: "", ChangedAt: 1700000000100, Status: "Disconnected", Detail: "eof"},
			{StationID: st2, ItemName: "air_temp", ChangedAt: 1700000060000, Status: "Normal", Detail: ""},
		},
	}

	raw, err := EncodeRelayFeed(want)
	require.NoError(t, err)

	got, err := DecodeRelayFeed(raw)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestCodecRejectsInvalidPayloads(t *testing.T) {
	_, err := EncodeBatch(Batch{Columns: []DataColumn{{ItemName: "x", Timestamps: []int64{1}, Values: []float64{1, 2}}}})
	require.Error(t, err)

	_, err = EncodeBatch(Batch{Columns: []DataColumn{{ItemName: "", Timestamps: []int64{1}, Values: []float64{1}}}})
	require.Error(t, err)

	_, err = DecodeBatch([]byte{1, 0, 0, 0, 0})
	require.Error(t, err)
	_, err = DecodeBatch([]byte{99, 0, 0})
	require.Error(t, err)
	_, err = DecodeRelayFeed([]byte{1, 0})
	require.Error(t, err)

	raw, err := EncodeBatch(Batch{Columns: []DataColumn{{ItemName: "x", Timestamps: []int64{1, 2}, Values: []float64{3, 4}}}})
	require.NoError(t, err)
	_, err = DecodeBatch(raw[:len(raw)-3])
	require.Error(t, err)
	_, err = DecodeBatch(append(raw, 0))
	require.Error(t, err)

	// Invalid has_more flags bits must be rejected.
	badBatch := append([]byte(nil), raw...)
	badBatch[1] = 0x04
	_, err = DecodeBatch(badBatch)
	require.Error(t, err)

	feedRaw, err := EncodeRelayFeed(RelayFeed{LogID: uuid.New(), DataHasMore: true, StatusHasMore: true})
	require.NoError(t, err)
	gotFeed, err := DecodeRelayFeed(feedRaw)
	require.NoError(t, err)
	require.True(t, gotFeed.DataHasMore)
	require.True(t, gotFeed.StatusHasMore)

	_, err = EncodeRelayBackfill(RelayBackfill{CompletedCount: -1})
	require.Error(t, err)
	_, err = DecodeRelayBackfill([]byte{1, 0})
	require.Error(t, err)
	bfRaw, err := EncodeRelayBackfill(RelayBackfill{LogID: uuid.New()})
	require.NoError(t, err)
	badBF := append([]byte(nil), bfRaw...)
	badBF[17] = 0x04
	_, err = DecodeRelayBackfill(badBF)
	require.Error(t, err)
	_, err = DecodeRelayBackfill(append(bfRaw, 0))
	require.Error(t, err)
}

func TestRelayBackfillRoundTrip(t *testing.T) {
	st1 := uuid.New()
	st2 := uuid.New()
	want := RelayBackfill{
		LogID:          uuid.New(),
		CompletedCount: 2,
		HasMore:        true,
		HasNextCursor:  true,
		NextAfterMicro: 1700000060123456,
		NextAfterSeq:   4201,
		Columns: []DataColumn{
			{
				StationID:  st1,
				ItemName:   "water_conductivity",
				Timestamps: []int64{1700000000000, 1700000060000},
				Values:     []float64{41.2, 42.8},
			},
		},
		StatusEvents: []StatusEvent{
			{StationID: st1, ItemName: "", ChangedAt: 1700000000000, Status: "Normal", Detail: ""},
			{StationID: st2, ItemName: "water_conductivity", ChangedAt: 1700000060123, Status: "Abnormal", Detail: "timeout"},
		},
	}

	raw, err := EncodeRelayBackfill(want)
	require.NoError(t, err)

	got, err := DecodeRelayBackfill(raw)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

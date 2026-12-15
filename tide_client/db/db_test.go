package db

import (
	"math"
	"path/filepath"
	"testing"

	"tide/internal/common"
	"tide/internal/syncwire"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecordRoundAndEdgeTransitions(t *testing.T) {
	require.NoError(t, ResetFixtures())

	// Seed already left item1=Normal (status seq 1), item2=Normal then Abnormal (status seq 2,3).
	batch, err := ReadNextBatch(0, 0, 100)
	require.NoError(t, err)
	assert.Equal(t, SeedColumns, batch.Columns)
	assert.Len(t, batch.StatusEvents, 3)

	// Repeated failure on already-Abnormal item2 must NOT write data or status events.
	changed, err := RecordRound([]Sample{{ItemName: "item2", RecordedAt: 1300, Value: nil, Detail: "timeout"}})
	require.NoError(t, err)
	assert.False(t, changed)

	// NaN/Inf is treated as a failure transition with detail="non-finite" (item1: Normal -> Abnormal).
	nanVal := math.NaN()
	changed, err = RecordRound([]Sample{{ItemName: "item1", RecordedAt: 1400, Value: &nanVal}})
	require.NoError(t, err)
	assert.True(t, changed)

	// GPIO item inserts data without emitting Normal/Abnormal status events.
	gpioVal := 1.0
	changed, err = RecordRound([]Sample{{ItemName: "gpio1", RecordedAt: 1500, Value: &gpioVal, IsGPIO: true}})
	require.NoError(t, err)
	assert.True(t, changed)

	batch2, err := ReadNextBatch(batch.DataMaxSeq, batch.StatusMaxSeq, 100)
	require.NoError(t, err)
	assert.Equal(t, []syncwire.DataColumn{{ItemName: "gpio1", Timestamps: []int64{1500}, Values: []float64{1}}}, batch2.Columns)
	assert.Equal(t, []syncwire.StatusEvent{{ItemName: "item1", ChangedAt: 1400, Status: common.Abnormal, Detail: "non-finite"}}, batch2.StatusEvents)

	latest, err := GetItemsLatestStatus()
	require.NoError(t, err)
	statusByName := make(map[string]common.Status)
	for _, s := range latest {
		statusByName[s.ItemName] = s.Status
	}
	assert.Equal(t, common.Abnormal, statusByName["item1"])
	assert.Equal(t, common.Abnormal, statusByName["item2"])
	assert.Equal(t, common.NoStatus, statusByName["gpio1"])
}

func TestReadNextBatchPreservesOtherCursorWhenOneTableEmpty(t *testing.T) {
	require.NoError(t, ResetFixtures())

	// Add data without changing status (item1 stays Normal).
	v := 2.5
	changed, err := RecordRound([]Sample{{ItemName: "item1", RecordedAt: 2000, Value: &v}})
	require.NoError(t, err)
	assert.True(t, changed)

	batch, err := ReadNextBatch(2, 3, 100)
	require.NoError(t, err)
	assert.EqualValues(t, 3, batch.DataMaxSeq)
	assert.EqualValues(t, 3, batch.StatusMaxSeq, "StatusMaxSeq must stay at afterStatusSeq when no new status events exist")
	assert.False(t, batch.DataHasMore)
	assert.False(t, batch.StatusHasMore)
	assert.Len(t, batch.Columns, 1)
	assert.Empty(t, batch.StatusEvents)
}

func TestReadNextBatchReportsIndependentHasMoreFlags(t *testing.T) {
	require.NoError(t, ResetFixtures())
	// Seed has 2 item_data rows and 3 status_events rows.
	// With limit=2: data fits exactly (DataHasMore=false), status has 1 remaining (StatusHasMore=true).
	b1, err := ReadNextBatch(0, 0, 2)
	require.NoError(t, err)
	assert.False(t, b1.DataHasMore)
	assert.True(t, b1.StatusHasMore)
	assert.Len(t, b1.StatusEvents, 2)

	b2, err := ReadNextBatch(b1.DataMaxSeq, b1.StatusMaxSeq, 2)
	require.NoError(t, err)
	assert.False(t, b2.DataHasMore)
	assert.False(t, b2.StatusHasMore)
	assert.Empty(t, b2.Columns)
	assert.Len(t, b2.StatusEvents, 1)
}

func TestReconcileSyncStateAndAck(t *testing.T) {
	require.NoError(t, ResetFixtures())

	// Initial handshake establishes server_log_id="srv1".
	st, err := ReconcileSyncState("srv1", 0, 0)
	require.NoError(t, err)
	assert.Equal(t, "srv1", st.ServerLogID)
	assert.EqualValues(t, 0, st.AckedDataSeq)

	require.NoError(t, SaveAck(50, 12))
	// Out-of-order smaller SaveAck must not rewind acked watermark.
	require.NoError(t, SaveAck(10, 3))
	st, err = GetSyncState()
	require.NoError(t, err)
	assert.EqualValues(t, 50, st.AckedDataSeq)
	assert.EqualValues(t, 12, st.AckedStatusSeq)

	// Server backup rollback with same server_log_id rewinds local cursor to server's smaller seq.
	st, err = ReconcileSyncState("srv1", 30, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 30, st.AckedDataSeq)
	assert.EqualValues(t, 10, st.AckedStatusSeq)

	// Server rebuild with new server_log_id resets cursors to server's values.
	st, err = ReconcileSyncState("srv2", 0, 0)
	require.NoError(t, err)
	assert.Equal(t, "srv2", st.ServerLogID)
	assert.EqualValues(t, 0, st.AckedDataSeq)
	assert.EqualValues(t, 0, st.AckedStatusSeq)
}

func TestCleanOutdatedRespectsAckAndBatches(t *testing.T) {
	require.NoError(t, ResetFixtures())

	// Seed 2100 additional rows across item_data and status_events.
	const extra = cleanBatchSize*2 + 50
	tx, err := db.Begin()
	require.NoError(t, err)
	for i := range extra {
		_, err = tx.Exec(`insert into item_data(item_id, recorded_at, value) values (1, ?, 1.0)`, 2000+int64(i))
		require.NoError(t, err)
		_, err = tx.Exec(`insert into status_events(item_id, changed_at, status, detail) values (1, ?, 'Normal', '')`, 2000+int64(i))
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())

	// Ack only up to seq 2 (data) and 3 (status) — newer unacked rows must survive any cutoff!
	require.NoError(t, SaveAck(2, 3))
	delData, delStatus, err := CleanOutdated(1_000_000)
	require.NoError(t, err)
	assert.EqualValues(t, 2, delData)
	assert.EqualValues(t, 3, delStatus)

	remaining, err := ReadNextBatch(0, 0, 5000)
	require.NoError(t, err)
	var countData int
	for _, col := range remaining.Columns {
		countData += len(col.Timestamps)
	}
	assert.Equal(t, extra, countData, "unacked data rows must never be deleted")
	assert.Equal(t, extra, len(remaining.StatusEvents), "unacked status rows must never be deleted")

	// Acknowledge everything and run CleanOutdated: multi-batch cleanup clears all expired rows,
	// while current status remains intact in items.
	require.NoError(t, SaveAck(remaining.DataMaxSeq, remaining.StatusMaxSeq))
	delData, delStatus, err = CleanOutdated(1_000_000)
	require.NoError(t, err)
	assert.EqualValues(t, extra, delData)
	assert.EqualValues(t, extra, delStatus)

	afterClean, err := ReadNextBatch(0, 0, 100)
	require.NoError(t, err)
	assert.True(t, afterClean.Empty())

	latest, err := GetItemsLatestStatus()
	require.NoError(t, err)
	assert.Len(t, latest, 2, "current item status must survive status_events cleanup")
}

func TestPathFromDSN(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		dsn    string
		want   string
		wantOK bool
	}{
		{name: "fileWithParams", dsn: "file:data.db?_journal_mode=WAL&_foreign_keys=on", want: ".", wantOK: true},
		{name: "fileNoParams", dsn: "file:data.db", want: ".", wantOK: true},
		{name: "bareName", dsn: "data.db", want: ".", wantOK: true},
		{name: "memory", dsn: "file::memory:", want: "", wantOK: false},
		{name: "bareMemory", dsn: ":memory:", want: "", wantOK: false},
		{name: "namedMemory", dsn: "file:data.db?cache=shared&mode=memory", want: "", wantOK: false},
		{name: "empty", dsn: "", want: "", wantOK: false},
		{name: "subDir", dsn: "file:tide/data.db", want: "tide", wantOK: true},
		{name: "absPath", dsn: `file:/home/pi/tide/data.db?_journal_mode=WAL`, want: `/home/pi/tide`, wantOK: true},
		{name: "rootDir", dsn: `file:/data.db`, want: `/`, wantOK: true},
		{name: "windowsPath", dsn: `file:C:/tide/data.db`, want: `C:/tide`, wantOK: true},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir, ok := PathFromDSN(tt.dsn)
			if ok != tt.wantOK {
				t.Fatalf("PathFromDSN(%q) ok = %v, want %v", tt.dsn, ok, tt.wantOK)
			}
			if ok && dir != filepath.FromSlash(tt.want) {
				t.Fatalf("PathFromDSN(%q) dir = %q, want %q", tt.dsn, dir, filepath.FromSlash(tt.want))
			}
		})
	}
}

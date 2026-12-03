package db

import (
	"tide/internal/common"
	"tide/internal/syncwire"

	"github.com/google/uuid"
)

// 本文件是 db 和 controller 两个包的测试共用的固定数据。它不能放进 _test.go
// （那样 controller 的测试引用不到），所以特意不依赖 testing 包，免得把测试框架
// 链接进正式程序。

var (
	SeedColumns = []syncwire.DataColumn{
		{ItemName: "item1", Timestamps: []int64{1100}, Values: []float64{1}},
		{ItemName: "item2", Timestamps: []int64{1100}, Values: []float64{1}},
	}
	SeedStatusEvents = []syncwire.StatusEvent{
		{ItemName: "item1", ChangedAt: 1100, Status: common.Normal},
		{ItemName: "item2", ChangedAt: 1200, Status: common.Abnormal, Detail: "timeout"},
	}
)

// ResetFixtures 清空测试库，重新初始化 sync_state，并写入默认测试样本。
func ResetFixtures() error {
	_, err := db.Exec(`
		delete from item_data;
		delete from status_events;
		delete from items;
		delete from sync_state;
	`)
	if err != nil {
		return err
	}
	if _, err = db.Exec(`insert into sync_state(id, client_log_id) values (1, ?)`, uuid.NewString()); err != nil {
		return err
	}
	if err = EnsureItems([]string{"item1", "item2"}, nil); err != nil {
		return err
	}

	v1 := 1.0
	if _, err = RecordRound([]Sample{
		{ItemName: "item1", RecordedAt: 1100, Value: &v1},
		{ItemName: "item2", RecordedAt: 1100, Value: &v1},
		{ItemName: "item2", RecordedAt: 1200, Value: nil, Detail: "timeout"},
	}); err != nil {
		return err
	}
	return nil
}

package db

import (
	"tide/internal/common"

	"github.com/google/uuid"
)

func (s *dbSuite) TestDelItem() {
	got, err := DelItem(station1.Id, item1.Name)
	s.Require().NoError(err)
	s.EqualValues(1, got)

	items, err := GetItems(station1.Id)
	s.Require().NoError(err)
	s.Empty(items, "soft-deleted item must not be returned by GetItems")

	// Historical data must remain accessible after soft-delete.
	his, err := GetDataHistory(station1.Id, item1.Name, 0, 3)
	s.Require().NoError(err)
	s.Equal(data, his)
}

func (s *dbSuite) TestEditItem() {
	err := EditItem(item1)
	s.Require().NoError(err)
}

func (s *dbSuite) TestGetAvailableItems() {
	got, err := GetAvailableItems()
	s.Require().NoError(err)
	s.Equal([]common.StationItemStruct{{StationId: station1.Id, ItemName: item1.Name}}, got)
}

func (s *dbSuite) TestGetItems() {
	got, err := GetItems(station1.Id)
	s.Require().NoError(err)
	s.Equal([]Item{item1}, got)
}

func (s *dbSuite) TestGetItemByID() {
	got, err := GetItemByID(item1.Id)
	s.Require().NoError(err)
	s.Equal(item1, got)
}

func (s *dbSuite) TestRemoveAllAvailable() {
	err := RemoveAvailableByUpstreamId(upstream1.Id)
	s.Require().NoError(err)
}

func (s *dbSuite) TestSyncItem() {
	got, err := SyncItem(upstream1Item1)
	s.Require().NoError(err)
	s.EqualValues(0, got)
}

func (s *dbSuite) TestUpdateAvailableItems() {
	got, err := UpdateAvailableItems(upstream1.Id, map[uuid.UUID][]string{upstream1Station1.Id: {item1.Name}})
	s.Require().NoError(err)
	s.EqualValues(1, got)
}

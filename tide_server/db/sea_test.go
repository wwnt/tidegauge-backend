package db

import (
	"fmt"

	"github.com/stretchr/testify/require"
)

func (s *dbSuite) TestUpdateSeaLevelAndGlossBatch() {
	t := s.T()

	// Exceed batchSize (200) to verify multi-batch chunked insert + atomic replacement.
	levels := make([]StationSeaLevel, 450)
	for i := range levels {
		levels[i] = StationSeaLevel{
			Code:  fmt.Sprintf("ST%03d", i),
			Lat:   float64(i) * 0.1,
			Lon:   float64(i) * -0.1,
			Level: 1.25 + float64(i)*0.01,
		}
	}
	require.NoError(t, UpdateSeaLevel(levels))

	var count int
	require.NoError(t, TideDB.QueryRow("select count(*) from station_sea_level").Scan(&count))
	require.Equal(t, 450, count)

	// Replacement should leave only the new rows.
	require.NoError(t, UpdateSeaLevel(levels[:5]))
	require.NoError(t, TideDB.QueryRow("select count(*) from station_sea_level").Scan(&count))
	require.Equal(t, 5, count)

	gloss := make([]GlossStation, 250)
	for i := range gloss {
		gloss[i] = GlossStation{
			Id:              i + 1,
			Name:            fmt.Sprintf("Gloss%03d", i),
			Country:         "TEST",
			Latitude:        1.5,
			Longitude:       2.5,
			LatestPsmsl:     "2021-11",
			LatestPsmslRlr:  "2021-11",
			LatestBodc:      "2021",
			LatestSonel:     "2026-05-24",
			LatestJasl:      "2023-11-23",
			LatestUhslcFast: "2026-05-24",
			LatestVliz:      "2026-10-23",
		}
	}
	require.NoError(t, UpdateStationInfoGlossAll(gloss))
	require.NoError(t, TideDB.QueryRow("select count(*) from station_info_gloss_all").Scan(&count))
	require.Equal(t, 250, count)

	require.NoError(t, UpdateStationInfoGlossAll(gloss[:3]))
	require.NoError(t, TideDB.QueryRow("select count(*) from station_info_gloss_all").Scan(&count))
	require.Equal(t, 3, count)
}

package syncwire

import (
	"bytes"
	"encoding/binary"
	"testing"

	"tide/internal/common"

	"github.com/stretchr/testify/require"
)

func TestFrameAndHelpersRoundTrip(t *testing.T) {
	var buf bytes.Buffer

	hello := Hello{
		Identifier:  "lagos1",
		ClientLogID: "c-log",
		ServerLogID: "s-log",
		Devices:     common.StringMapMap{"dev1": {"water_level": "item1"}},
		Cameras:     []string{"cam1"},
	}
	require.NoError(t, WriteJSONFrame(&buf, FrameHello, hello))
	require.NoError(t, WriteFrame(&buf, FramePushAck, EncodePushAck(123, 45)))
	require.NoError(t, WriteFrame(&buf, FrameCameraResp, EncodeCameraResp([]byte("jpeg"), "")))
	require.NoError(t, WriteFrame(&buf, FrameCameraResp, EncodeCameraResp(nil, "boom")))

	kind, payload, err := ReadFrame(&buf, 0)
	require.NoError(t, err)
	require.Equal(t, FrameHello, kind)
	var gotHello Hello
	require.NoError(t, DecodeJSON(payload, &gotHello))
	require.Equal(t, hello, gotHello)

	kind, payload, err = ReadFrame(&buf, 0)
	require.NoError(t, err)
	require.Equal(t, FramePushAck, kind)
	dSeq, sSeq, err := DecodePushAck(payload)
	require.NoError(t, err)
	require.Equal(t, int64(123), dSeq)
	require.Equal(t, int64(45), sSeq)

	kind, payload, err = ReadFrame(&buf, 0)
	require.NoError(t, err)
	require.Equal(t, FrameCameraResp, kind)
	img, errMsg, err := DecodeCameraResp(payload)
	require.NoError(t, err)
	require.Equal(t, []byte("jpeg"), img)
	require.Empty(t, errMsg)

	kind, payload, err = ReadFrame(&buf, 0)
	require.NoError(t, err)
	require.Equal(t, FrameCameraResp, kind)
	img, errMsg, err = DecodeCameraResp(payload)
	require.NoError(t, err)
	require.Nil(t, img)
	require.Equal(t, "boom", errMsg)
}

func TestReadFrameRejectsOversizedPayload(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteByte(FramePushBatch)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], 2048)
	buf.Write(lenBuf[:])

	_, _, err := ReadFrame(&buf, 1024)
	require.Error(t, err)
}

func TestURLBuilders(t *testing.T) {
	u, err := StationURL("http://192.168.1.6:7100/")
	require.NoError(t, err)
	require.Equal(t, "http://192.168.1.6:7100/sync/station", u)

	u, err = RelayConfigURL("https://example.com/api/")
	require.NoError(t, err)
	require.Equal(t, "https://example.com/api/relay/config", u)

	u, err = RelayFeedURL("http://192.168.11.90")
	require.NoError(t, err)
	require.Equal(t, "http://192.168.11.90/relay/feed", u)

	u, err = RelayBackfillURL("http://192.168.11.90/api/")
	require.NoError(t, err)
	require.Equal(t, "http://192.168.11.90/api/relay/backfill", u)

	_, err = StationURL("192.168.1.6:7100")
	require.Error(t, err)
}

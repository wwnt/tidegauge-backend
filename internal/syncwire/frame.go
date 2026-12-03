package syncwire

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"tide/internal/common"
)

const (
	FrameHello      uint8 = 1
	FrameHelloAck   uint8 = 2
	FramePushBatch  uint8 = 3
	FramePushAck    uint8 = 4
	FrameCameraReq  uint8 = 5
	FrameCameraResp uint8 = 6
)

const frameHeaderSize = 5 // 1 byte kind + 4 bytes big-endian uint32 payload length

// Hello is sent by a station immediately after opening the main yamux stream.
type Hello struct {
	Identifier  string              `json:"identifier"`
	ClientLogID string              `json:"client_log_id"`
	ServerLogID string              `json:"server_log_id"`
	Devices     common.StringMapMap `json:"devices"`
	Cameras     []string            `json:"cameras"`
	GPIOItems   []string            `json:"gpio_items,omitempty"`
}

// HelloAck returns the server's active log generation and persisted cursors for this station.
type HelloAck struct {
	ServerLogID    string `json:"server_log_id"`
	AckedDataSeq   int64  `json:"acked_data_seq"`
	AckedStatusSeq int64  `json:"acked_status_seq"`
}

// CameraReq asks a connected station to grab an ONVIF snapshot for CameraName.
type CameraReq struct {
	CameraName string `json:"camera_name"`
}

// WriteFrame writes a single [kind:1][length:4BE][payload] frame to w.
func WriteFrame(w io.Writer, kind uint8, payload []byte) error {
	if int64(len(payload)) > DefaultMaxFrameBytes {
		return fmt.Errorf("frame payload too large: %d > %d", len(payload), DefaultMaxFrameBytes)
	}
	buf := make([]byte, frameHeaderSize+len(payload))
	buf[0] = kind
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload)))
	copy(buf[frameHeaderSize:], payload)
	return writeAll(w, buf)
}

func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		b = b[n:]
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// ReadFrame reads a single [kind:1][length:4BE][payload] frame from r.
func ReadFrame(r io.Reader, maxBytes int64) (uint8, []byte, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxFrameBytes
	}
	var hdr [frameHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	kind := hdr[0]
	n := int64(binary.BigEndian.Uint32(hdr[1:5]))
	if n > maxBytes {
		return 0, nil, fmt.Errorf("frame too large: %d > %d", n, maxBytes)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return kind, payload, nil
}

// WriteJSONFrame marshals v as JSON and writes it with the specified frame kind.
func WriteJSONFrame(w io.Writer, kind uint8, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFrame(w, kind, b)
}

// DecodeJSON unmarshals a JSON payload into dst.
func DecodeJSON(payload []byte, dst any) error {
	return json.Unmarshal(payload, dst)
}

// EncodePushAck encodes the 16-byte acknowledgment payload (data_seq, status_seq).
func EncodePushAck(dataSeq, statusSeq int64) []byte {
	var b [16]byte
	binary.BigEndian.PutUint64(b[0:8], uint64(dataSeq))
	binary.BigEndian.PutUint64(b[8:16], uint64(statusSeq))
	return b[:]
}

// DecodePushAck decodes a 16-byte acknowledgment payload.
func DecodePushAck(payload []byte) (dataSeq, statusSeq int64, err error) {
	if len(payload) != 16 {
		return 0, 0, fmt.Errorf("invalid push ack length: %d", len(payload))
	}
	dataSeq = int64(binary.BigEndian.Uint64(payload[0:8]))
	statusSeq = int64(binary.BigEndian.Uint64(payload[8:16]))
	return dataSeq, statusSeq, nil
}

// EncodeCameraResp encodes a camera snapshot response: [uvarint len(errMsg)][errMsg][imgBytes].
func EncodeCameraResp(img []byte, errMsg string) []byte {
	var hdr [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(hdr[:], uint64(len(errMsg)))
	buf := make([]byte, n+len(errMsg)+len(img))
	copy(buf, hdr[:n])
	copy(buf[n:], errMsg)
	copy(buf[n+len(errMsg):], img)
	return buf
}

// DecodeCameraResp decodes a camera snapshot response encoded by EncodeCameraResp.
func DecodeCameraResp(payload []byte) (img []byte, errMsg string, err error) {
	errLen, n := binary.Uvarint(payload)
	if n <= 0 {
		return nil, "", errors.New("invalid camera response header")
	}
	rest := payload[n:]
	if errLen > uint64(len(rest)) {
		return nil, "", errors.New("truncated camera error message")
	}
	errMsg = string(rest[:errLen])
	imgBytes := rest[errLen:]
	if len(imgBytes) > 0 {
		img = make([]byte, len(imgBytes))
		copy(img, imgBytes)
	}
	return img, errMsg, nil
}

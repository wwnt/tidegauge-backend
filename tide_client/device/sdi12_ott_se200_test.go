package device

import (
	"bytes"
	"testing"

	"tide/tide_client/connwrap"
	"tide/tide_client/protocol/sdi12"
)

func TestSE200ReadOnceVerifiesByReReadAndAppliesCorrection(t *testing.T) {
	t.Parallel()

	d, ok := getRegisteredDevice("SE200").(*se200)
	if !ok {
		t.Fatal("SE200 is not registered as *se200")
	}

	conn := &scriptedSDI12Conn{
		responses: [][]byte{
			[]byte("200101\r\n2\r\n"), // 2C! ack + service request
			[]byte("2+09.500\r\n"),    // 2D0! pass 1: bit flip
			[]byte("2+01.500\r\n"),    // 2D0! pass 2: real reading
			[]byte("2+01.500\r\n"),    // 2D0! pass 3: tie-breaker confirms 1.500
		},
	}
	session := sdi12.NewSession(connwrap.NewBusWithQuietTime(conn, 0), sdi12.ModeArduino)

	got := d.readOnce(session, "2", 7, 0.25, 0)
	if got == nil {
		t.Fatal("SE200 readOnce returned nil, want 1.75")
	}
	if *got != 1.75 {
		t.Fatalf("SE200 reading = %v, want 1.75", *got)
	}

	wantWrites := [][]byte{
		{'2', 'C', '!', 7, 0xFF},
		{'2', 'D', '0', '!', 7, 0xFF},
		{'2', 'D', '0', '!', 7, 0xFF},
		{'2', 'D', '0', '!', 7, 0xFF},
	}
	if len(conn.writes) != len(wantWrites) {
		t.Fatalf("writes = %d, want %d", len(conn.writes), len(wantWrites))
	}
	for i, w := range wantWrites {
		if !bytes.Equal(conn.writes[i], w) {
			t.Fatalf("writes[%d] = %v, want %v", i, conn.writes[i], w)
		}
	}
}

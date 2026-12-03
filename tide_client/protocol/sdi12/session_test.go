package sdi12

import (
	"bytes"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"tide/tide_client/connWrap"
)

type stubConnCommon struct {
	mu          sync.Mutex
	readResults []stubReadResult
	readIndex   int
	readOffset  int
	writes      [][]byte
	writeSignal chan struct{}
	resetCalls  int
}

type stubReadResult struct {
	data []byte
	err  error
}

func (s *stubConnCommon) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for s.readIndex < len(s.readResults) {
		res := s.readResults[s.readIndex]
		if s.readOffset < len(res.data) {
			n := copy(p, res.data[s.readOffset:])
			s.readOffset += n
			if s.readOffset == len(res.data) {
				s.readIndex++
				s.readOffset = 0
				return n, res.err
			}
			return n, nil
		}
		s.readIndex++
		s.readOffset = 0
		if res.err != nil {
			return 0, res.err
		}
	}
	return 0, io.EOF
}

func (s *stubConnCommon) Write(p []byte) (int, error) {
	s.mu.Lock()
	s.writes = append(s.writes, append([]byte(nil), p...))
	sig := s.writeSignal
	s.mu.Unlock()

	if sig != nil {
		select {
		case sig <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

func (s *stubConnCommon) ResetInputBuffer() error {
	s.mu.Lock()
	s.resetCalls++
	s.mu.Unlock()
	return nil
}

func withCRC(body string) []byte {
	crc := EncodeCRC(ComputeCRC([]byte(body)))
	out := make([]byte, 0, len(body)+5)
	out = append(out, body...)
	out = append(out, crc[:]...)
	out = append(out, '\r', '\n')
	return out
}

func fastSession(conn connWrap.ConnCommon, mode Mode) *Session {
	s := NewSession(connWrap.NewBusWithQuietTime(conn, 0), mode)
	s.errorSettleDelay = 0
	return s
}

func waitForWrite(t *testing.T, rawConn *stubConnCommon) {
	t.Helper()

	select {
	case <-rawConn.writeSignal:
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for request write")
	}
}

func waitForBusUnlock(t *testing.T, bus *connWrap.Bus) time.Duration {
	t.Helper()

	locked := make(chan time.Duration, 1)
	start := time.Now()
	go func() {
		bus.Lock()
		locked <- time.Since(start)
		bus.Unlock()
	}()

	select {
	case d := <-locked:
		return d
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for bus unlock")
		return 0
	}
}

func TestSDI12CRCVectorAndBitFlips(t *testing.T) {
	t.Parallel()

	// Standard CRC-16/ARC check value ("123456789" -> 0xBB3D, SDI-12 v1.3 §4.4.12)
	// and SDI-12 3-byte ASCII encoding.
	for _, tc := range []struct {
		input   string
		wantCRC uint16
		wantEnc string
	}{
		{input: "123456789", wantCRC: 0xBB3D, wantEnc: "Kl}"},
		{input: "0+3.14", wantCRC: 0xFC5A, wantEnc: "OqZ"},
		{input: "0+24.3+12.8", wantCRC: 0x8F9C, wantEnc: `H~\`},
	} {
		gotCRC := ComputeCRC([]byte(tc.input))
		if gotCRC != tc.wantCRC {
			t.Fatalf("ComputeCRC(%q) = 0x%04X, want 0x%04X", tc.input, gotCRC, tc.wantCRC)
		}
		gotEnc := EncodeCRC(gotCRC)
		if string(gotEnc[:]) != tc.wantEnc {
			t.Fatalf("EncodeCRC(0x%04X) = %q, want %q", gotCRC, gotEnc[:], tc.wantEnc)
		}
	}

	// Single-bit flip anywhere in a realistic PLS-C CRC frame must fail verification.
	valid := withCRC("1-0.001+19.51+52.31")
	vals, stripped, err := parseDataLine(valid, '1', true)
	if err != nil || stripped != 0 {
		t.Fatalf("parseDataLine(valid) = (%v, %d, %v), want clean parse", vals, stripped, err)
	}
	for byteIdx := 0; byteIdx < len(valid)-2; byteIdx++ {
		for bit := 0; bit < 7; bit++ {
			corrupted := append([]byte(nil), valid...)
			corrupted[byteIdx] ^= 1 << bit
			if _, _, err := parseDataLine(corrupted, '1', true); err == nil {
				t.Fatalf("bit flip at byte %d bit %d (%q) unexpectedly passed CRC", byteIdx, bit, corrupted)
			}
		}
	}
}

func TestConcurrentMeasurementFramesArduinoCommand(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		useCRC bool
		want   []byte
	}{
		{name: "plain", useCRC: false, want: []byte{'1', 'C', '!', 4, arduinoCommandEnd}},
		{name: "crc", useCRC: true, want: []byte{'1', 'C', 'C', '!', 4, arduinoCommandEnd}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rawConn := &stubConnCommon{
				readResults: []stubReadResult{{data: []byte("100505\r\n")}},
			}
			session := fastSession(rawConn, ModeArduino)

			err := session.ConcurrentMeasurement(MeasureOptions{
				Addr:          "1",
				ExtraWakeTime: 4,
				UseCRC:        tc.useCRC,
				ExpectedAck:   "100505",
			})
			if err != nil {
				t.Fatalf("ConcurrentMeasurement returned error: %v", err)
			}
			if len(rawConn.writes) != 1 || !bytes.Equal(rawConn.writes[0], tc.want) {
				t.Fatalf("writes = %v, want %v", rawConn.writes, tc.want)
			}
			if rawConn.resetCalls != 1 {
				t.Fatalf("ResetInputBuffer called %d times, want 1", rawConn.resetCalls)
			}
		})
	}
}

func TestGetDataParsesMultipleArduinoResponses(t *testing.T) {
	t.Parallel()

	rawConn := &stubConnCommon{
		readResults: []stubReadResult{
			{data: []byte("0+1.23+4.56\r\n")},
			{data: []byte("0-7.89\r\n")},
		},
	}
	session := fastSession(rawConn, ModeArduino)

	values, err := session.GetData(DataOptions{
		Addr:            "0",
		ExtraWakeTime:   3,
		ResultsExpected: 3,
	})
	if err != nil {
		t.Fatalf("GetData returned error: %v", err)
	}

	wantValues := []float64{1.23, 4.56, -7.89}
	if len(values) != len(wantValues) {
		t.Fatalf("len(values) = %d, want %d", len(values), len(wantValues))
	}
	for i, want := range wantValues {
		if values[i] == nil || *values[i] != want {
			t.Fatalf("values[%d] = %v, want %v", i, values[i], want)
		}
	}

	wantWrites := [][]byte{
		{'0', 'D', '0', '!', 3, arduinoCommandEnd},
		{'0', 'D', '1', '!', 3, arduinoCommandEnd},
	}
	if len(rawConn.writes) != len(wantWrites) {
		t.Fatalf("len(writes) = %d, want %d", len(rawConn.writes), len(wantWrites))
	}
	for i, want := range wantWrites {
		if !bytes.Equal(rawConn.writes[i], want) {
			t.Fatalf("writes[%d] = %v, want %v", i, rawConn.writes[i], want)
		}
	}
	if rawConn.resetCalls != len(wantWrites) {
		t.Fatalf("ResetInputBuffer called %d times, want %d", rawConn.resetCalls, len(wantWrites))
	}
}

func TestConcurrentMeasurementHoldsBusAfterParseError(t *testing.T) {
	rawConn := &stubConnCommon{
		readResults: []stubReadResult{
			{data: []byte("N02\r\n")},
			{data: []byte("N02\r\n")},
		},
		writeSignal: make(chan struct{}, 2),
	}
	session := NewSession(connWrap.NewBusWithQuietTime(rawConn, 0), ModeNative)

	errCh := make(chan error, 1)
	go func() {
		errCh <- session.ConcurrentMeasurement(MeasureOptions{
			Addr:        "1",
			ExpectedAck: "100505",
		})
	}()

	waitForWrite(t, rawConn)
	lockedAfter := waitForBusUnlock(t, session.bus)
	err := <-errCh
	if err == nil {
		t.Fatal("ConcurrentMeasurement returned nil error, want parse error")
	}
	if errors.Is(err, connWrap.ErrTimeout) {
		t.Fatalf("ConcurrentMeasurement returned timeout error, want non-timeout parse error: %v", err)
	}
	if lockedAfter < 800*time.Millisecond {
		t.Fatalf("bus unlocked after %v, want at least 800ms settle time", lockedAfter)
	}
}

func TestGetDataHoldsBusAfterParseError(t *testing.T) {
	rawConn := &stubConnCommon{
		readResults: []stubReadResult{
			{data: []byte("0x\r\n")},
			{data: []byte("0x\r\n")},
			{data: []byte("0x\r\n")},
		},
		writeSignal: make(chan struct{}, 3),
	}
	session := NewSession(connWrap.NewBusWithQuietTime(rawConn, 0), ModeNative)

	errCh := make(chan error, 1)
	go func() {
		_, err := session.GetData(DataOptions{
			Addr:            "0",
			ResultsExpected: 1,
		})
		errCh <- err
	}()

	waitForWrite(t, rawConn)
	lockedAfter := waitForBusUnlock(t, session.bus)
	err := <-errCh
	if err == nil {
		t.Fatal("GetData returned nil error, want parse error")
	}
	if errors.Is(err, connWrap.ErrTimeout) {
		t.Fatalf("GetData returned timeout error, want non-timeout parse error: %v", err)
	}
	if lockedAfter < 800*time.Millisecond {
		t.Fatalf("bus unlocked after %v, want at least 800ms settle time", lockedAfter)
	}
}

// reopenableConn 是支持重开的 stubConnCommon，记录被要求重开的次数。
type reopenableConn struct {
	stubConnCommon
	reopens int
}

func (c *reopenableConn) Reopen(string) { c.reopens++ }

// 现场事故的复现：Arduino 不再回任何字节，每次 C!/CC! 都只是读超时，串口本身不报错。
// 连续 DefaultSilentRequestLimit 次之后必须要求传输层重开端口，否则会一直超时到进程重启。
func TestConcurrentMeasurementReopensTransportThatStoppedAnswering(t *testing.T) {
	rawConn := &reopenableConn{}
	for range connWrap.DefaultSilentRequestLimit {
		rawConn.readResults = append(rawConn.readResults, stubReadResult{err: connWrap.ErrTimeout})
	}
	session := NewSession(connWrap.NewBusWithQuietTime(rawConn, 0), ModeArduino)

	for attempt := 1; attempt <= connWrap.DefaultSilentRequestLimit; attempt++ {
		err := session.ConcurrentMeasurement(MeasureOptions{
			Addr:          "1",
			ExtraWakeTime: 4,
			UseCRC:        true,
			ExpectedAck:   "100505",
		})
		if !errors.Is(err, connWrap.ErrTimeout) {
			t.Fatalf("attempt %d: error = %v, want a timeout", attempt, err)
		}

		wantReopens := 0
		if attempt == connWrap.DefaultSilentRequestLimit {
			wantReopens = 1
		}
		if rawConn.reopens != wantReopens {
			t.Fatalf("attempt %d: transport reopened %d times, want %d", attempt, rawConn.reopens, wantReopens)
		}
	}
}

func TestMeasureRecoversFromCorruptedAckAndCRCFrameErrors(t *testing.T) {
	t.Parallel()

	d0Good := withCRC("1+1.234+22.50+51.20")
	d0BadCRC := append([]byte(nil), d0Good...)
	d0BadCRC[4] = '9' // silent digit flip caught by CRC-16

	d1Good := withCRC("1+33.40+32.768")
	// Prepend noise including a stray '1' before the true CRC frame.
	d1WithLeadingNoise := append([]byte{0x00, '1', 0xfe}, d1Good...)

	rawConn := &stubConnCommon{
		readResults: []stubReadResult{
			{data: []byte("109505\r\n")},         // corrupted ttt on 1CC! -> retry
			{data: []byte("\x00\xfe100505\r\n")}, // leading noise + valid ack
			{data: d0BadCRC},                     // 1D0! attempt 1: CRC mismatch -> retry
			{err: connWrap.ErrTimeout},           // 1D0! attempt 2: lost command -> retry
			{data: d0Good},                       // 1D0! attempt 3: valid
			{data: d1WithLeadingNoise},           // 1D1! attempt 1: leading noise stripped + CRC ok
		},
	}
	session := fastSession(rawConn, ModeArduino)

	vals, err := session.Measure(
		MeasureOptions{
			Addr:          "1",
			ExtraWakeTime: 4,
			UseCRC:        true,
			ExpectedAck:   "100505",
		},
		DataOptions{
			Addr:            "1",
			ExtraWakeTime:   4,
			ResultsExpected: 5,
			UseCRC:          true,
		},
	)
	if err != nil {
		t.Fatalf("Measure returned error: %v", err)
	}

	want := []float64{1.234, 22.50, 51.20, 33.40, 32.768}
	if len(vals) != len(want) {
		t.Fatalf("len(vals) = %d, want %d", len(vals), len(want))
	}
	for i, w := range want {
		if vals[i] == nil || *vals[i] != w {
			t.Fatalf("vals[%d] = %v, want %v", i, vals[i], w)
		}
	}
	// Expect: 2x 1CC!, 3x 1D0!, 1x 1D1! = 6 writes total.
	if len(rawConn.writes) != 6 {
		t.Fatalf("write count = %d, want 6 (%q)", len(rawConn.writes), rawConn.writes)
	}
}

func TestParseDataLineRejectsNonSDI12SyntaxAndMidFrameTruncation(t *testing.T) {
	t.Parallel()

	badFrames := []string{
		"1+e\r\n",
		"1+1e5\r\n",
		"1+\r\n",
		"1-\r\n",
		"1+1.2.3\r\n",
		"1+Inf\r\n",
		"1+NaN\r\n",
		"1+1_000\r\n",
		"N02\r\n",
		"2+01.001",        // missing CRLF
		"x+12+3.4\r\n",    // corrupted addr must NOT match '2' inside "+12+3.4"
		"+2+01.001\r\n",   // leading '+' must not skip sign
		"2+01.001abc\r\n", // trailing garbage
	}
	for _, frame := range badFrames {
		if vals, _, err := parseDataLine([]byte(frame), '2', false); err == nil {
			t.Fatalf("parseDataLine(%q) unexpectedly succeeded with %v", frame, vals)
		}
	}

	// Leading noise without '+'/'-' before addr+value is cleanly stripped.
	vals, stripped, err := parseDataLine([]byte("\x00\xffN2+01.234\r\n"), '2', false)
	if err != nil {
		t.Fatalf("parseDataLine with leading noise failed: %v", err)
	}
	if stripped != 3 || len(vals) != 1 || vals[0] != 1.234 {
		t.Fatalf("got vals=%v stripped=%d, want [1.234] stripped=3", vals, stripped)
	}
}

func TestMatchAckLineServiceRequestGuardsAgainstPrintableNoise(t *testing.T) {
	t.Parallel()

	if _, ok := matchAckLine([]byte("N02\r\n"), "2"); ok {
		t.Fatal("matchAckLine falsely accepted N02 as service request 2")
	}
	if stripped, ok := matchAckLine([]byte("\x00\xff2\r\n"), "2"); !ok || stripped != 2 {
		t.Fatalf("matchAckLine failed on control-prefixed service request: ok=%v stripped=%d", ok, stripped)
	}
	if stripped, ok := matchAckLine([]byte("N200101\r\n"), "200101"); !ok || stripped != 1 {
		t.Fatalf("matchAckLine failed on 6-byte ack with leading byte: ok=%v stripped=%d", ok, stripped)
	}
}

func TestGetDataVerifyByReReadCatchesSilentBitFlip(t *testing.T) {
	t.Parallel()

	t.Run("agreeOnTwoReads", func(t *testing.T) {
		t.Parallel()
		rawConn := &stubConnCommon{
			readResults: []stubReadResult{
				{data: []byte("2+01.234\r\n")},
				{data: []byte("2+01.234\r\n")},
			},
		}
		session := fastSession(rawConn, ModeArduino)
		vals, err := session.GetData(DataOptions{
			Addr:            "2",
			ExtraWakeTime:   7,
			ResultsExpected: 1,
			VerifyByReRead:  true,
		})
		if err != nil || len(vals) != 1 || *vals[0] != 1.234 {
			t.Fatalf("got (%v, %v), want [1.234]", vals, err)
		}
		if len(rawConn.writes) != 2 {
			t.Fatalf("writes = %d, want 2", len(rawConn.writes))
		}
	})

	t.Run("tieBreakerCorrectsPass1BitFlip", func(t *testing.T) {
		t.Parallel()
		rawConn := &stubConnCommon{
			readResults: []stubReadResult{
				{data: []byte("2+09.234\r\n")}, // bit-flipped pass 1
				{data: []byte("2+01.234\r\n")}, // clean pass 2
				{data: []byte("2+01.234\r\n")}, // clean pass 3 -> majority 1.234
			},
		}
		session := fastSession(rawConn, ModeArduino)
		vals, err := session.GetData(DataOptions{
			Addr:            "2",
			ExtraWakeTime:   7,
			ResultsExpected: 1,
			VerifyByReRead:  true,
		})
		if err != nil || len(vals) != 1 || *vals[0] != 1.234 {
			t.Fatalf("got (%v, %v), want [1.234]", vals, err)
		}
	})

	t.Run("rejectsThreeWayDisagreement", func(t *testing.T) {
		t.Parallel()
		rawConn := &stubConnCommon{
			readResults: []stubReadResult{
				{data: []byte("2+09.234\r\n")},
				{data: []byte("2+01.234\r\n")},
				{data: []byte("2+05.234\r\n")},
			},
		}
		session := fastSession(rawConn, ModeArduino)
		if _, err := session.GetData(DataOptions{
			Addr:            "2",
			ExtraWakeTime:   7,
			ResultsExpected: 1,
			VerifyByReRead:  true,
		}); err == nil {
			t.Fatal("expected error when all three reads disagree")
		}
	})

	t.Run("acceptsPass1IfSensorClearsBufferOnReRead", func(t *testing.T) {
		t.Parallel()
		rawConn := &stubConnCommon{
			readResults: []stubReadResult{
				{data: []byte("2+01.234\r\n")},
				{data: []byte("2\r\n")},
				{data: []byte("2\r\n")},
			},
		}
		session := fastSession(rawConn, ModeArduino)
		vals, err := session.GetData(DataOptions{
			Addr:            "2",
			ExtraWakeTime:   7,
			ResultsExpected: 1,
			VerifyByReRead:  true,
		})
		if err != nil || len(vals) != 1 || *vals[0] != 1.234 {
			t.Fatalf("got (%v, %v), want graceful fallback to [1.234]", vals, err)
		}
	})

	t.Run("recoversFromSingleStrayServiceRequestOnReRead", func(t *testing.T) {
		t.Parallel()
		rawConn := &stubConnCommon{
			readResults: []stubReadResult{
				{data: []byte("2+01.234\r\n")},
				{data: []byte("2\r\n")},        // single stray service request -> retry
				{data: []byte("2+01.234\r\n")}, // verified on retry
			},
		}
		session := fastSession(rawConn, ModeArduino)
		vals, err := session.GetData(DataOptions{
			Addr:            "2",
			ExtraWakeTime:   7,
			ResultsExpected: 1,
			VerifyByReRead:  true,
		})
		if err != nil || len(vals) != 1 || *vals[0] != 1.234 {
			t.Fatalf("got (%v, %v), want [1.234]", vals, err)
		}
	})
}

// dynamicConn answers each SDI-12 request by address/command so concurrent
// Measure calls from two devices can prove their transactions never interleave.
type dynamicConn struct {
	mu      sync.Mutex
	history []string
	pending []byte
}

func (c *dynamicConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cmd := string(p)
	c.history = append(c.history, cmd)
	switch cmd {
	case "1CC!":
		c.pending = []byte("100505\r\n")
	case "1D0!":
		c.pending = withCRC("1+1.000+20.00+50.00")
	case "1D1!":
		c.pending = withCRC("1+35.00+32.000")
	case "2C!":
		c.pending = []byte("200101\r\n2\r\n")
	case "2D0!":
		c.pending = []byte("2+03.456\r\n")
	default:
		c.pending = nil
	}
	return len(p), nil
}

func (c *dynamicConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) == 0 {
		return 0, connWrap.ErrTimeout
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

func (c *dynamicConn) ResetInputBuffer() error {
	c.mu.Lock()
	c.pending = nil
	c.mu.Unlock()
	return nil
}

func TestMeasureSerializesTwoDevicesWithoutInterleaving(t *testing.T) {
	t.Parallel()

	conn := &dynamicConn{}
	session := fastSession(conn, ModeNative)

	var wg sync.WaitGroup
	errs := make(chan error, 2)

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := session.Measure(
			MeasureOptions{Addr: "1", UseCRC: true, ExpectedAck: "100505", Wait: 30 * time.Millisecond},
			DataOptions{Addr: "1", ResultsExpected: 5, UseCRC: true},
		)
		errs <- err
	}()
	go func() {
		defer wg.Done()
		_, err := session.Measure(
			MeasureOptions{Addr: "2", ExpectedAck: "200101", ExpectServiceRequest: true, Wait: 30 * time.Millisecond},
			DataOptions{Addr: "2", ResultsExpected: 1, VerifyByReRead: true},
		)
		errs <- err
	}()
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Measure failed: %v", err)
		}
	}

	// Verify one device completed its entire C/CC -> D0/D1 sequence before the other started.
	if len(conn.history) != 6 {
		t.Fatalf("history = %v, want 6 commands", conn.history)
	}
	firstAddr := conn.history[0][0]
	var switched bool
	for _, cmd := range conn.history {
		if cmd[0] != firstAddr {
			switched = true
		} else if switched {
			t.Fatalf("commands from two devices interleaved: %v", conn.history)
		}
	}
}

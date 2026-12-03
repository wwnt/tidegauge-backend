package sdi12

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"tide/internal/common"
	"tide/tide_client/connwrap"
)

type Mode int

const (
	ModeNative Mode = iota
	ModeArduino
)

const (
	arduinoCommandEnd byte = 0xFF

	defaultMaxLineBytes      = 128
	defaultErrorSettleDelay  = time.Second
	defaultMeasureAttempts   = 2
	defaultDataFrameAttempts = 3
)

var errLineTooLong = errors.New("sdi-12 line exceeded maximum length")

// MeasureOptions configures a concurrent SDI-12 measurement command (aC! or aCC!).
type MeasureOptions struct {
	Addr                 string
	ExtraWakeTime        byte
	UseCRC               bool          // send aCC! (SDI-12 v1.3) instead of aC!
	ExpectedAck          string        // expected atttnn line without CRLF (e.g. "100505")
	ExpectServiceRequest bool          // wait for trailing "a\r\n" line (e.g. OTT SE 200 quirk)
	Wait                 time.Duration // measurement wait after ack before reading data
}

// DataOptions configures reading buffered measurement values via aD0!..aD9!.
type DataOptions struct {
	Addr            string
	ExtraWakeTime   byte
	ResultsExpected int
	UseCRC          bool // verify 3-char SDI-12 v1.3 CRC-16 on each aD<n>! line
	VerifyByReRead  bool // for SDI-12 v1.2 sensors without CRC: read twice and require agreement (3rd read tie-breaker)
}

type Session struct {
	bus               *connwrap.Bus
	mode              Mode
	maxLineBytes      int
	errorSettleDelay  time.Duration
	measureAttempts   int
	dataFrameAttempts int
}

func NewSession(bus *connwrap.Bus, mode Mode) *Session {
	return &Session{
		bus:               bus,
		mode:              mode,
		maxLineBytes:      defaultMaxLineBytes,
		errorSettleDelay:  defaultErrorSettleDelay,
		measureAttempts:   defaultMeasureAttempts,
		dataFrameAttempts: defaultDataFrameAttempts,
	}
}

func (s *Session) unlockBus(err *error) {
	// A malformed SDI-12 reply may still be draining from the sensor after
	// parsing fails. Keep the bus reserved long enough for that tail to end
	// before another device starts its next exchange.
	if err != nil && *err != nil && !errors.Is(*err, connwrap.ErrTimeout) {
		time.Sleep(s.errorSettleDelay)
	}
	s.bus.Unlock()
}

// Measure runs a concurrent measurement, waits for the sensor to finish, and
// retrieves its buffered values under a single bus lock so devices sharing one
// SDI-12 line cannot interleave commands, wake breaks, or service requests.
func (s *Session) Measure(mOpts MeasureOptions, dOpts DataOptions) (values []*float64, err error) {
	if len(mOpts.Addr) != 1 {
		return nil, &connwrap.Error{Type: connwrap.ErrDevice, Err: fmt.Errorf("invalid SDI-12 address %q", mOpts.Addr)}
	}
	if len(dOpts.Addr) != 1 {
		return nil, &connwrap.Error{Type: connwrap.ErrDevice, Err: fmt.Errorf("invalid SDI-12 address %q", dOpts.Addr)}
	}
	if dOpts.ResultsExpected <= 0 {
		return nil, &connwrap.Error{Type: connwrap.ErrDevice, Err: fmt.Errorf("invalid expected result count %d", dOpts.ResultsExpected)}
	}

	s.bus.Lock()
	defer s.unlockBus(&err)

	if err = s.measureLocked(mOpts); err != nil {
		return nil, err
	}
	if mOpts.Wait > 0 {
		time.Sleep(mOpts.Wait)
	}
	values, err = s.getDataLocked(dOpts)
	return values, err
}

// ConcurrentMeasurement starts a concurrent measurement (aC! or aCC!) and waits
// opts.Wait before returning.
func (s *Session) ConcurrentMeasurement(opts MeasureOptions) (err error) {
	if len(opts.Addr) != 1 {
		return &connwrap.Error{Type: connwrap.ErrDevice, Err: fmt.Errorf("invalid SDI-12 address %q", opts.Addr)}
	}

	{
		s.bus.Lock()
		err = s.measureLocked(opts)
		s.unlockBus(&err)
		if err != nil {
			return err
		}
	}
	if opts.Wait > 0 {
		time.Sleep(opts.Wait)
	}
	return nil
}

// GetData reads buffered values via aD0!..aD9! after a measurement completes.
func (s *Session) GetData(opts DataOptions) (values []*float64, err error) {
	if len(opts.Addr) != 1 {
		return nil, &connwrap.Error{Type: connwrap.ErrDevice, Err: fmt.Errorf("invalid SDI-12 address %q", opts.Addr)}
	}
	if opts.ResultsExpected <= 0 {
		return nil, &connwrap.Error{Type: connwrap.ErrDevice, Err: fmt.Errorf("invalid expected result count %d", opts.ResultsExpected)}
	}

	s.bus.Lock()
	defer s.unlockBus(&err)

	values, err = s.getDataLocked(opts)
	return values, err
}

func (s *Session) frameCommand(cmd string, extraWakeTime byte) []byte {
	input := []byte(cmd)
	if s.mode == ModeArduino {
		input = append(input, extraWakeTime, arduinoCommandEnd)
	}
	return input
}

// readLine reads byte-by-byte through s.bus.Read until '\n' or maxLineBytes.
// Reading one byte at a time prevents over-reading past a line terminator (so
// multi-line replies like SE200's ack + service request stay aligned) and avoids
// caching stale bytes in a user-space bufio.Reader across Bus.ResetInputBuffer().
func (s *Session) readLine() ([]byte, error) {
	buf := make([]byte, 0, 48)
	var b [1]byte
	for len(buf) < s.maxLineBytes {
		n, err := s.bus.Read(b[:])
		if n > 0 {
			buf = append(buf, b[0])
			if b[0] == '\n' {
				return buf, nil
			}
		}
		if err != nil {
			return buf, err
		}
	}
	return buf, errLineTooLong
}

func (s *Session) measureLocked(opts MeasureOptions) error {
	cmd := opts.Addr + "C!"
	if opts.UseCRC {
		cmd = opts.Addr + "CC!"
	}
	input := s.frameCommand(cmd, opts.ExtraWakeTime)

	maxAttempts := max(s.measureAttempts, 1)
	var lastErr error
	var needSettle bool

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 && needSettle {
			time.Sleep(s.errorSettleDelay)
		}
		needSettle = false

		if _, writeErr := s.bus.Write(input); writeErr != nil {
			return &connwrap.Error{Type: connwrap.ErrIO, Send: input, Err: writeErr}
		}

		rawAck, readErr := s.readLine()
		if readErr != nil {
			if len(rawAck) == 0 {
				// Pure silence (e.g. ErrTimeout with 0 bytes) or immediate I/O error:
				// do not retry here so Bus.silentRequests counts one silent exchange
				// per poll and triggers automatic reopen at DefaultSilentRequestLimit.
				return &connwrap.Error{Type: connwrap.ErrIO, Send: input, Err: readErr}
			}
			// Partial bytes arrived before timeout/EOF/overflow: bus noise corrupted the frame.
			lastErr = &connwrap.Error{
				Type:     connwrap.ErrParse,
				Send:     input,
				Received: rawAck,
				Err:      fmt.Errorf("incomplete ack (raw=%x): %w", rawAck, readErr),
			}
			if !errors.Is(readErr, connwrap.ErrTimeout) && !errors.Is(readErr, errLineTooLong) {
				return lastErr
			}
			needSettle = !errors.Is(readErr, connwrap.ErrTimeout)
			if attempt < maxAttempts {
				slog.Debug("Retrying SDI-12 measurement after incomplete ack",
					"addr", opts.Addr, "cmd", cmd, "attempt", attempt, "error", lastErr)
			}
			continue
		}

		stripped, ok := matchAckLine(rawAck, opts.ExpectedAck)
		if !ok {
			lastErr = &connwrap.Error{
				Type:     connwrap.ErrParse,
				Send:     input,
				Received: rawAck,
				Err:      fmt.Errorf("unexpected ack %q (raw=%x), want %q", common.Printable(rawAck), rawAck, opts.ExpectedAck),
			}
			if attempt < maxAttempts {
				slog.Debug("Retrying SDI-12 measurement after corrupted ack",
					"addr", opts.Addr, "cmd", cmd, "attempt", attempt, "error", lastErr)
			}
			continue
		}
		if stripped > 0 {
			slog.Debug("Stripped leading SDI-12 noise from ack",
				"addr", opts.Addr, "cmd", cmd, "stripped_bytes", stripped, "raw_hex", fmt.Sprintf("%x", rawAck))
		}

		if opts.ExpectServiceRequest {
			rawSR, srErr := s.readLine()
			if srErr != nil {
				errType := connwrap.ErrIO
				if len(rawSR) > 0 {
					errType = connwrap.ErrParse
				}
				lastErr = &connwrap.Error{
					Type:     errType,
					Send:     input,
					Received: rawSR,
					Err:      fmt.Errorf("service request failed (raw=%x): %w", rawSR, srErr),
				}
				// Stop immediately on non-timeout transport errors with 0 bytes (e.g. closed port/EOF).
				if len(rawSR) == 0 && !errors.Is(srErr, connwrap.ErrTimeout) {
					return lastErr
				}
				needSettle = !errors.Is(srErr, connwrap.ErrTimeout)
				if attempt < maxAttempts {
					slog.Debug("Retrying SDI-12 measurement after service request error",
						"addr", opts.Addr, "cmd", cmd, "attempt", attempt, "error", lastErr)
				}
				continue
			}
			srStripped, srOK := matchAckLine(rawSR, opts.Addr)
			if !srOK {
				lastErr = &connwrap.Error{
					Type:     connwrap.ErrParse,
					Send:     input,
					Received: rawSR,
					Err:      fmt.Errorf("unexpected service request %q (raw=%x), want %q", common.Printable(rawSR), rawSR, opts.Addr),
				}
				if attempt < maxAttempts {
					slog.Debug("Retrying SDI-12 measurement after corrupted service request",
						"addr", opts.Addr, "cmd", cmd, "attempt", attempt, "error", lastErr)
				}
				continue
			}
			if srStripped > 0 {
				slog.Debug("Stripped leading SDI-12 noise from service request",
					"addr", opts.Addr, "stripped_bytes", srStripped, "raw_hex", fmt.Sprintf("%x", rawSR))
			}
		}

		if attempt > 1 {
			slog.Info("Recovered SDI-12 measurement on retry", "addr", opts.Addr, "cmd", cmd, "attempt", attempt)
		}
		return nil
	}

	return lastErr
}

func (s *Session) getDataLocked(opts DataOptions) ([]*float64, error) {
	pass1, _, err := s.readDataPass(opts, false)
	if err != nil {
		return nil, err
	}
	if !opts.VerifyByReRead {
		return floatSliceToPtrs(pass1), nil
	}

	pass2, empty2, err := s.readDataPass(opts, true)
	if empty2 {
		slog.Warn("SDI-12 sensor returned empty buffer on confirmation re-read; accepting initial reading",
			"addr", opts.Addr, "values", pass1)
		return floatSliceToPtrs(pass1), nil
	}
	if err != nil {
		return nil, err
	}
	if slices.Equal(pass1, pass2) {
		return floatSliceToPtrs(pass1), nil
	}

	slog.Warn("SDI-12 re-read mismatch detected; performing tie-breaker read",
		"addr", opts.Addr, "pass1", pass1, "pass2", pass2)
	pass3, _, err := s.readDataPass(opts, false)
	if err != nil {
		return nil, err
	}
	if slices.Equal(pass3, pass1) {
		slog.Info("SDI-12 tie-breaker matched pass 1", "addr", opts.Addr, "values", pass1)
		return floatSliceToPtrs(pass1), nil
	}
	if slices.Equal(pass3, pass2) {
		slog.Info("SDI-12 tie-breaker matched pass 2", "addr", opts.Addr, "values", pass2)
		return floatSliceToPtrs(pass2), nil
	}
	return nil, &connwrap.Error{
		Type: connwrap.ErrParse,
		Err:  fmt.Errorf("conflicting SDI-12 readings across 3 reads: %v, %v, %v", pass1, pass2, pass3),
	}
}

func (s *Session) readDataPass(opts DataOptions, isVerifyPass bool) (values []float64, emptyOnVerify bool, err error) {
	maxAttempts := max(s.dataFrameAttempts, 1)
	addrByte := opts.Addr[0]

	for cmdNumber := 0; len(values) < opts.ResultsExpected && cmdNumber <= 9; cmdNumber++ {
		cmd := opts.Addr + "D" + strconv.Itoa(cmdNumber) + "!"
		input := s.frameCommand(cmd, opts.ExtraWakeTime)

		var frameVals []float64
		var lastErr error
		var emptyCount int
		var needSettle bool

		for attempt := 1; attempt <= maxAttempts; attempt++ {
			if attempt > 1 && needSettle {
				time.Sleep(s.errorSettleDelay)
			}
			needSettle = false

			if _, writeErr := s.bus.Write(input); writeErr != nil {
				return nil, false, &connwrap.Error{Type: connwrap.ErrIO, Send: input, Err: writeErr}
			}

			raw, readErr := s.readLine()
			if readErr != nil {
				if !errors.Is(readErr, connwrap.ErrTimeout) && len(raw) == 0 {
					return nil, false, &connwrap.Error{Type: connwrap.ErrIO, Send: input, Err: readErr}
				}
				errType := connwrap.ErrIO
				if len(raw) > 0 {
					errType = connwrap.ErrParse
				}
				lastErr = &connwrap.Error{
					Type:     errType,
					Send:     input,
					Received: raw,
					Err:      fmt.Errorf("incomplete data frame (raw=%x): %w", raw, readErr),
				}
				// Stop immediately on non-timeout transport errors (e.g. closed port / EOF).
				if !errors.Is(readErr, connwrap.ErrTimeout) && !errors.Is(readErr, errLineTooLong) {
					return nil, false, lastErr
				}
				needSettle = !errors.Is(readErr, connwrap.ErrTimeout)
				if attempt < maxAttempts {
					slog.Debug("Retrying SDI-12 data frame after read error",
						"addr", opts.Addr, "cmd", cmd, "attempt", attempt, "error", lastErr)
				}
				continue
			}

			if cmdNumber == 0 && isEmptyDataResponse(raw, addrByte, opts.UseCRC) {
				emptyCount++
				if isVerifyPass && emptyCount >= 2 {
					return nil, true, nil
				}
				lastErr = &connwrap.Error{
					Type:     connwrap.ErrParse,
					Send:     input,
					Received: raw,
					Err:      fmt.Errorf("empty data response (raw=%x)", raw),
				}
				if attempt < maxAttempts {
					slog.Debug("Retrying SDI-12 data frame after empty response",
						"addr", opts.Addr, "cmd", cmd, "attempt", attempt)
				}
				continue
			}

			parsed, stripped, parseErr := parseDataLine(raw, addrByte, opts.UseCRC)
			if parseErr != nil {
				lastErr = &connwrap.Error{
					Type:     connwrap.ErrParse,
					Send:     input,
					Received: raw,
					Err:      parseErr,
				}
				if attempt < maxAttempts {
					slog.Debug("Retrying SDI-12 data frame after parse/CRC failure",
						"addr", opts.Addr, "cmd", cmd, "attempt", attempt, "error", lastErr)
				}
				continue
			}

			if stripped > 0 {
				slog.Debug("Stripped leading SDI-12 noise from data frame",
					"addr", opts.Addr, "cmd", cmd, "stripped_bytes", stripped, "raw_hex", fmt.Sprintf("%x", raw))
			}
			if attempt > 1 {
				slog.Info("Recovered SDI-12 data frame on retry",
					"addr", opts.Addr, "cmd", cmd, "attempt", attempt)
			}
			frameVals = parsed
			lastErr = nil
			break
		}

		if lastErr != nil {
			return nil, false, lastErr
		}
		values = append(values, frameVals...)
	}

	if len(values) != opts.ResultsExpected {
		return nil, false, &connwrap.Error{
			Type: connwrap.ErrParse,
			Err:  fmt.Errorf("wrong number of data: got %d, want %d", len(values), opts.ResultsExpected),
		}
	}
	return values, false, nil
}

func floatSliceToPtrs(vals []float64) []*float64 {
	out := make([]*float64, len(vals))
	for i := range vals {
		v := vals[i]
		out[i] = &v
	}
	return out
}

// matchAckLine verifies a CRLF-terminated ack or service-request line.
// For 6+ byte acks (e.g. "100505"), arbitrary leading bus-noise bytes before
// the exact expected suffix are tolerated. For short responses (e.g. 1-byte
// service request "2"), only leading non-printable control noise is stripped so
// corrupted ASCII frames like "N02\r\n" are never falsely accepted.
func matchAckLine(raw []byte, expected string) (stripped int, ok bool) {
	if !bytes.HasSuffix(raw, []byte("\r\n")) {
		return 0, false
	}
	line := raw[:len(raw)-2]
	exp := []byte(expected)
	if bytes.Equal(line, exp) {
		return 0, true
	}
	if len(line) <= len(exp) || !bytes.HasSuffix(line, exp) {
		return 0, false
	}
	prefix := line[:len(line)-len(exp)]
	if len(exp) < 6 {
		for _, b := range prefix {
			if b >= 0x20 && b < 0x7F {
				return 0, false
			}
		}
	}
	return len(prefix), true
}

func isEmptyDataResponse(raw []byte, addr byte, withCRC bool) bool {
	if !bytes.HasSuffix(raw, []byte("\r\n")) {
		return false
	}
	line := raw[:len(raw)-2]
	// Strip only leading non-printable control noise.
	start := 0
	for start < len(line) && (line[start] < 0x20 || line[start] >= 0x7F) {
		start++
	}
	trimmed := line[start:]
	if withCRC {
		if len(trimmed) != 4 || trimmed[0] != addr {
			return false
		}
		wantCRC := EncodeCRC(ComputeCRC(trimmed[:1]))
		return bytes.Equal(trimmed[1:4], wantCRC[:])
	}
	return len(trimmed) == 1 && trimmed[0] == addr
}

// parseDataLine validates a CRLF-terminated aD<n>! response line, tolerating
// leading bus noise before the sensor address byte.
func parseDataLine(raw []byte, addr byte, withCRC bool) (values []float64, stripped int, err error) {
	if !bytes.HasSuffix(raw, []byte("\r\n")) {
		return nil, 0, fmt.Errorf("missing CRLF terminator (raw=%x)", raw)
	}
	line := raw[:len(raw)-2]

	if withCRC {
		const minCRCLen = 1 + 2 + 3 // addr + "+0" + 3 CRC bytes
		if len(line) < minCRCLen {
			return nil, 0, fmt.Errorf("data frame too short for CRC (raw=%x)", raw)
		}
		var sawAddr bool
		for i := 0; i <= len(line)-minCRCLen; i++ {
			if line[i] != addr {
				continue
			}
			sawAddr = true
			candidate := line[i:]
			body := candidate[:len(candidate)-3]
			gotCRC := candidate[len(candidate)-3:]
			wantCRC := EncodeCRC(ComputeCRC(body))
			if !bytes.Equal(gotCRC, wantCRC[:]) {
				continue
			}
			vals, parseErr := parseSDI12Values(body[1:])
			if parseErr != nil {
				continue
			}
			return vals, i, nil
		}
		if sawAddr {
			return nil, 0, fmt.Errorf("CRC mismatch in SDI-12 data frame (raw=%x)", raw)
		}
		return nil, 0, fmt.Errorf("sensor address %q not found in SDI-12 data frame (raw=%x)", addr, raw)
	}

	const minPlainLen = 1 + 2 // addr + "+0"
	if len(line) < minPlainLen {
		return nil, 0, fmt.Errorf("data frame too short (raw=%x)", raw)
	}
	// Never skip past a '+' or '-' sign when stripping leading noise in non-CRC
	// mode, so a corrupted address on a multi-value frame (e.g. "x+12+3.4" when
	// addr='2') cannot truncate the leading value and match "2+3.4" mid-frame.
	for i := 0; i <= len(line)-minPlainLen; i++ {
		if line[i] == '+' || line[i] == '-' {
			break
		}
		if line[i] == addr && (line[i+1] == '+' || line[i+1] == '-') {
			vals, parseErr := parseSDI12Values(line[i+1:])
			if parseErr != nil {
				return nil, 0, fmt.Errorf("%w (raw=%x)", parseErr, raw)
			}
			return vals, i, nil
		}
	}
	return nil, 0, fmt.Errorf("invalid SDI-12 data frame for addr %q (raw=%x)", addr, raw)
}

// parseSDI12Values parses one or more strictly formatted SDI-12 signed decimal
// values (pdddd.ddd). Non-SDI-12 numeric forms such as scientific notation,
// hex floats, underscores, spaces, NaN, or Inf are rejected.
func parseSDI12Values(payload []byte) ([]float64, error) {
	if len(payload) == 0 {
		return nil, errors.New("empty value payload")
	}
	if payload[0] != '+' && payload[0] != '-' {
		return nil, fmt.Errorf("value payload must start with sign, got %q", payload[0])
	}

	var values []float64
	i := 0
	for i < len(payload) {
		start := i
		if payload[i] != '+' && payload[i] != '-' {
			return nil, fmt.Errorf("expected sign at offset %d", i)
		}
		i++
		var digits int
		var dots int
		for i < len(payload) && payload[i] != '+' && payload[i] != '-' {
			c := payload[i]
			switch {
			case c >= '0' && c <= '9':
				digits++
			case c == '.':
				dots++
				if dots > 1 {
					return nil, fmt.Errorf("multiple decimal points in %q", payload[start:i+1])
				}
			default:
				return nil, fmt.Errorf("invalid character %q in SDI-12 value %q", c, payload[start:])
			}
			i++
		}
		if digits == 0 {
			return nil, fmt.Errorf("missing digits in SDI-12 value %q", payload[start:i])
		}
		f, err := strconv.ParseFloat(string(payload[start:i]), 64)
		if err != nil {
			return nil, fmt.Errorf("parse SDI-12 value %q: %w", payload[start:i], err)
		}
		values = append(values, f)
	}
	return values, nil
}

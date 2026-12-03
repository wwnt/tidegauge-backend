package connwrap

import (
	"errors"
	"fmt"
	"tide/internal/common"
)

var ErrTimeout = errors.New("timeout")

type ErrorType int

const (
	ErrIO ErrorType = iota
	ErrParse
	ErrDevice
	ErrItem
)

// Error records an error and the operation and input that caused it.
type Error struct {
	Type     ErrorType
	Send     []byte
	Received []byte
	Err      error
}

func (e *Error) Error() string {
	var ret string
	if e.Err != nil {
		ret = e.Err.Error()
	}
	if e.Send != nil {
		ret += fmt.Sprintf(", Send: %s", common.Printable(e.Send))
	}
	if e.Received != nil {
		ret += fmt.Sprintf(", Rcvd: %s", common.Printable(e.Received))
	}
	return ret
}

func (e *Error) Unwrap() error { return e.Err }

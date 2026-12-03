//go:build !linux

package tcp

import (
	"errors"
	"tide/tide_client/connwrap"
)

func StartTcp(_ string, _ uint32) (connwrap.ConnCommon, error) {
	return nil, errors.New("tcp connwrap is only supported on linux")
}

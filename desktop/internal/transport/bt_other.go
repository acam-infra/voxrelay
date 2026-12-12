//go:build !windows

package transport

import (
	"errors"
	"net"
)

var errBluetoothUnsupported = errors.New("transport: bluetooth RFCOMM listener is only supported on Windows")

func listenBluetoothRFCOMM() (net.Listener, error) {
	return nil, errBluetoothUnsupported
}

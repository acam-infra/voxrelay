//go:build windows

package transport

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/acam-infra/voxrelay/desktop/internal/protocol"
)

const (
	afBTH          = 32
	sockStream     = 1
	bthProtoRFCOMM = 3
	btPortAny      = 0xFFFFFFFF

	nsBTH              = 16
	rnrServiceRegister = 0
	rnrServiceDelete   = 2

	solSocket  = 0xFFFF
	soRcvTimeo = 0x1006
	soSndTimeo = 0x1005
	sdBoth     = 2

	wsaETimedOut = 10060
	socketError  = -1
	invalidSock  = ^uintptr(0)

	sockAddrBTHSize = 30
)

var (
	ws2Once sync.Once
	ws2Err  error

	modws2_32          = syscall.NewLazyDLL("ws2_32.dll")
	procSocket         = modws2_32.NewProc("socket")
	procBind           = modws2_32.NewProc("bind")
	procGetSockName    = modws2_32.NewProc("getsockname")
	procListen         = modws2_32.NewProc("listen")
	procAccept         = modws2_32.NewProc("accept")
	procRecv           = modws2_32.NewProc("recv")
	procSend           = modws2_32.NewProc("send")
	procSetSockOpt     = modws2_32.NewProc("setsockopt")
	procShutdown       = modws2_32.NewProc("shutdown")
	procCloseSocket    = modws2_32.NewProc("closesocket")
	procWSASetServiceW = modws2_32.NewProc("WSASetServiceW")
	procWSAGetLastErr  = modws2_32.NewProc("WSAGetLastError")
)

func ensureWinsock() error {
	ws2Once.Do(func() {
		var data syscall.WSAData
		ws2Err = syscall.WSAStartup(0x0202, &data)
	})
	return ws2Err
}

func wsaLastError() syscall.Errno {
	r, _, _ := procWSAGetLastErr.Call()
	return syscall.Errno(r)
}

// Win32 SOCKADDR_BTH is 1-byte packed (#include <pshpack1.h>):
//
//	[0:2]   USHORT   addressFamily (AF_BTH = 32)
//	[2:10]  BTH_ADDR btAddr        (uint64 LE, 48-bit MAC in low 6 bytes)
//	[10:26] GUID     serviceClassId
//	[26:30] ULONG    port          (RFCOMM channel or BT_PORT_ANY = 0xFFFFFFFF)
type rawSockAddrBTH [sockAddrBTHSize]byte

func makeSockAddrBTH(btAddr uint64, guid syscall.GUID, port uint32) rawSockAddrBTH {
	var raw rawSockAddrBTH
	binary.LittleEndian.PutUint16(raw[0:2], afBTH)
	binary.LittleEndian.PutUint64(raw[2:10], btAddr)
	binary.LittleEndian.PutUint32(raw[10:14], guid.Data1)
	binary.LittleEndian.PutUint16(raw[14:16], guid.Data2)
	binary.LittleEndian.PutUint16(raw[16:18], guid.Data3)
	copy(raw[18:26], guid.Data4[:])
	binary.LittleEndian.PutUint32(raw[26:30], port)
	return raw
}

func (r *rawSockAddrBTH) btAddr() uint64 {
	return binary.LittleEndian.Uint64(r[2:10])
}

func (r *rawSockAddrBTH) port() uint32 {
	return binary.LittleEndian.Uint32(r[26:30])
}

// Win32 SOCKET_ADDRESS and CSADDR_INFO (natural alignment).
type socketAddress struct {
	Sockaddr       *byte
	SockaddrLength int32
}

type csAddrInfo struct {
	LocalAddr  socketAddress
	RemoteAddr socketAddress
	SocketType int32
	Protocol   int32
}

// Win32 WSAQUERYSETW (natural alignment).
type wsaQuerySetW struct {
	Size                uint32
	ServiceInstanceName *uint16
	ServiceClassId      *syscall.GUID
	Version             uintptr
	Comment             *uint16
	NameSpace           uint32
	NSProviderId        *syscall.GUID
	Context             *uint16
	NumberOfProtocols   uint32
	Protocols           uintptr
	QueryString         *uint16
	NumberOfCsAddrs     uint32
	CsaBuffer           *csAddrInfo
	OutputFlags         uint32
	Blob                uintptr
}

func parseGUID(s string) (syscall.GUID, error) {
	clean := strings.ReplaceAll(strings.TrimSpace(s), "-", "")
	if len(clean) != 32 {
		return syscall.GUID{}, fmt.Errorf("transport: invalid GUID %q", s)
	}
	b, err := hex.DecodeString(clean)
	if err != nil {
		return syscall.GUID{}, fmt.Errorf("transport: decode GUID %q: %w", s, err)
	}
	var g syscall.GUID
	g.Data1 = binary.BigEndian.Uint32(b[0:4])
	g.Data2 = binary.BigEndian.Uint16(b[4:6])
	g.Data3 = binary.BigEndian.Uint16(b[6:8])
	copy(g.Data4[:], b[8:16])
	return g, nil
}

// btAddr implements net.Addr for Bluetooth Classic RFCOMM endpoints.
type btAddr struct {
	mac     uint64
	channel uint32
}

func (a btAddr) Network() string { return "bt-rfcomm" }

func (a btAddr) String() string {
	return fmt.Sprintf("%02X:%02X:%02X:%02X:%02X:%02X:%d",
		byte(a.mac>>40), byte(a.mac>>32), byte(a.mac>>24),
		byte(a.mac>>16), byte(a.mac>>8), byte(a.mac),
		a.channel,
	)
}

type btTimeoutError struct{}

func (btTimeoutError) Error() string   { return "transport: bluetooth i/o timeout" }
func (btTimeoutError) Timeout() bool   { return true }
func (btTimeoutError) Temporary() bool { return true }

type btListener struct {
	sock        uintptr
	local       btAddr
	boundAddr   rawSockAddrBTH
	serviceGUID syscall.GUID
	serviceName []uint16
	comment     []uint16
	sdpReg      bool

	closed    atomic.Bool
	closeOnce sync.Once
}

// listenBluetoothRFCOMM creates a Win32 AF_BTH RFCOMM listening socket, binds an
// available RFCOMM channel, and publishes an SDP service record for VoxRelay Audio.
func listenBluetoothRFCOMM() (net.Listener, error) {
	if err := ensureWinsock(); err != nil {
		return nil, fmt.Errorf("transport: WSAStartup: %w", err)
	}

	serviceGUID, err := parseGUID(protocol.BluetoothServiceUUID)
	if err != nil {
		return nil, err
	}

	sock, _, _ := procSocket.Call(afBTH, sockStream, bthProtoRFCOMM)
	if sock == invalidSock {
		return nil, fmt.Errorf("transport: bluetooth socket(AF_BTH): %w", wsaLastError())
	}

	bindAddr := makeSockAddrBTH(0, syscall.GUID{}, btPortAny)
	r, _, _ := procBind.Call(sock, uintptr(unsafe.Pointer(&bindAddr[0])), sockAddrBTHSize)
	if int32(r) == socketError {
		err := wsaLastError()
		_, _, _ = procCloseSocket.Call(sock)
		return nil, fmt.Errorf("transport: bluetooth bind: %w", err)
	}

	var boundAddr rawSockAddrBTH
	nameLen := int32(sockAddrBTHSize)
	r, _, _ = procGetSockName.Call(sock, uintptr(unsafe.Pointer(&boundAddr[0])), uintptr(unsafe.Pointer(&nameLen)))
	if int32(r) == socketError {
		err := wsaLastError()
		_, _, _ = procCloseSocket.Call(sock)
		return nil, fmt.Errorf("transport: bluetooth getsockname: %w", err)
	}

	r, _, _ = procListen.Call(sock, 4)
	if int32(r) == socketError {
		err := wsaLastError()
		_, _, _ = procCloseSocket.Call(sock)
		return nil, fmt.Errorf("transport: bluetooth listen: %w", err)
	}

	serviceName, err := syscall.UTF16FromString("VoxRelay Audio")
	if err != nil {
		_, _, _ = procCloseSocket.Call(sock)
		return nil, err
	}
	comment, err := syscall.UTF16FromString("VoxRelay low-latency audio bridge")
	if err != nil {
		_, _, _ = procCloseSocket.Call(sock)
		return nil, err
	}

	ln := &btListener{
		sock:        sock,
		local:       btAddr{mac: boundAddr.btAddr(), channel: boundAddr.port()},
		boundAddr:   boundAddr,
		serviceGUID: serviceGUID,
		serviceName: serviceName,
		comment:     comment,
	}

	if err := ln.setSDPService(rnrServiceRegister); err != nil {
		_, _, _ = procCloseSocket.Call(sock)
		return nil, fmt.Errorf("transport: bluetooth WSASetServiceW(register): %w", err)
	}
	ln.sdpReg = true
	return ln, nil
}

func (l *btListener) setSDPService(op uintptr) error {
	csAddr := csAddrInfo{
		LocalAddr: socketAddress{
			Sockaddr:       &l.boundAddr[0],
			SockaddrLength: sockAddrBTHSize,
		},
		RemoteAddr: socketAddress{
			Sockaddr:       &l.boundAddr[0],
			SockaddrLength: sockAddrBTHSize,
		},
		SocketType: sockStream,
		Protocol:   bthProtoRFCOMM,
	}

	var qs wsaQuerySetW
	qs.Size = uint32(unsafe.Sizeof(qs))
	qs.ServiceInstanceName = &l.serviceName[0]
	qs.ServiceClassId = &l.serviceGUID
	qs.Comment = &l.comment[0]
	qs.NameSpace = nsBTH
	qs.NumberOfCsAddrs = 1
	qs.CsaBuffer = &csAddr

	r, _, _ := procWSASetServiceW.Call(uintptr(unsafe.Pointer(&qs)), op, 0)
	runtime.KeepAlive(&csAddr)
	runtime.KeepAlive(&qs)
	runtime.KeepAlive(l)
	if int32(r) == socketError {
		return wsaLastError()
	}
	return nil
}

func (l *btListener) Accept() (net.Conn, error) {
	var peerAddr rawSockAddrBTH
	peerLen := int32(sockAddrBTHSize)
	clientSock, _, _ := procAccept.Call(l.sock, uintptr(unsafe.Pointer(&peerAddr[0])), uintptr(unsafe.Pointer(&peerLen)))
	if clientSock == invalidSock {
		if l.closed.Load() {
			return nil, net.ErrClosed
		}
		return nil, &net.OpError{
			Op:   "accept",
			Net:  "bt-rfcomm",
			Addr: l.local,
			Err:  wsaLastError(),
		}
	}
	return &btConn{
		sock:   clientSock,
		local:  l.local,
		remote: btAddr{mac: peerAddr.btAddr(), channel: peerAddr.port()},
	}, nil
}

func (l *btListener) Close() error {
	var closeErr error
	l.closeOnce.Do(func() {
		l.closed.Store(true)
		if l.sdpReg {
			_ = l.setSDPService(rnrServiceDelete)
			l.sdpReg = false
		}
		r, _, _ := procCloseSocket.Call(l.sock)
		if int32(r) == socketError {
			closeErr = wsaLastError()
		}
	})
	return closeErr
}

func (l *btListener) Addr() net.Addr {
	return l.local
}

// btConn wraps an accepted Win32 RFCOMM socket as a standard net.Conn.
type btConn struct {
	sock   uintptr
	local  btAddr
	remote btAddr

	closed    atomic.Bool
	closeOnce sync.Once
}

func (c *btConn) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	r, _, _ := procRecv.Call(c.sock, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), 0)
	n := int32(r)
	if n > 0 {
		return int(n), nil
	}
	if n == 0 {
		return 0, io.EOF
	}
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	err := wsaLastError()
	if err == wsaETimedOut {
		return 0, &net.OpError{
			Op:     "read",
			Net:    "bt-rfcomm",
			Source: c.local,
			Addr:   c.remote,
			Err:    btTimeoutError{},
		}
	}
	return 0, &net.OpError{
		Op:     "read",
		Net:    "bt-rfcomm",
		Source: c.local,
		Addr:   c.remote,
		Err:    err,
	}
}

func (c *btConn) Write(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	written := 0
	for written < len(b) {
		r, _, _ := procSend.Call(c.sock, uintptr(unsafe.Pointer(&b[written])), uintptr(len(b)-written), 0)
		n := int32(r)
		if n > 0 {
			written += int(n)
			continue
		}
		if c.closed.Load() {
			return written, net.ErrClosed
		}
		err := wsaLastError()
		if err == wsaETimedOut {
			return written, &net.OpError{
				Op:     "write",
				Net:    "bt-rfcomm",
				Source: c.local,
				Addr:   c.remote,
				Err:    btTimeoutError{},
			}
		}
		return written, &net.OpError{
			Op:     "write",
			Net:    "bt-rfcomm",
			Source: c.local,
			Addr:   c.remote,
			Err:    err,
		}
	}
	return written, nil
}

func (c *btConn) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		_, _, _ = procShutdown.Call(c.sock, sdBoth)
		r, _, _ := procCloseSocket.Call(c.sock)
		if int32(r) == socketError {
			closeErr = wsaLastError()
		}
	})
	return closeErr
}

func (c *btConn) LocalAddr() net.Addr  { return c.local }
func (c *btConn) RemoteAddr() net.Addr { return c.remote }

func (c *btConn) SetDeadline(t time.Time) error {
	if err := c.SetReadDeadline(t); err != nil {
		return err
	}
	return c.SetWriteDeadline(t)
}

func (c *btConn) SetReadDeadline(t time.Time) error {
	return c.setTimeout(soRcvTimeo, t)
}

func (c *btConn) SetWriteDeadline(t time.Time) error {
	return c.setTimeout(soSndTimeo, t)
}

func (c *btConn) setTimeout(opt uintptr, t time.Time) error {
	if c.closed.Load() {
		return net.ErrClosed
	}
	var ms uint32
	if !t.IsZero() {
		d := time.Until(t)
		if d <= 0 {
			ms = 1
		} else {
			ms = uint32(d.Milliseconds())
			if ms == 0 {
				ms = 1
			}
		}
	}
	r, _, _ := procSetSockOpt.Call(c.sock, solSocket, opt, uintptr(unsafe.Pointer(&ms)), unsafe.Sizeof(ms))
	if int32(r) == socketError {
		err := wsaLastError()
		if errors.Is(err, syscall.Errno(0)) {
			return nil
		}
		return &net.OpError{
			Op:     "set",
			Net:    "bt-rfcomm",
			Source: c.local,
			Addr:   c.remote,
			Err:    err,
		}
	}
	return nil
}

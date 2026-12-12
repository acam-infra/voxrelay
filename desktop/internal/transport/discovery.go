package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
)

// DiscoveryProbePrefix is the UDP datagram prefix sent by mobile clients to discover desktop servers on the LAN.
const DiscoveryProbePrefix = "VOXRELAY_DISCOVER"

// DiscoveryResponse is the JSON payload returned by the desktop server to LAN UDP discovery probes.
type DiscoveryResponse struct {
	Service   string `json:"service"`
	Hostname  string `json:"hostname"`
	TCPPort   int    `json:"tcp_port"`
	UDPPort   int    `json:"udp_port"`
	Bluetooth bool   `json:"bluetooth"`
}

type discoveryResponder struct {
	conn *net.UDPConn
	port int
	info func() DiscoveryResponse
}

func startDiscoveryResponder(port int, infoFn func() DiscoveryResponse) (*discoveryResponder, error) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
	if err != nil {
		return nil, fmt.Errorf("transport: listen discovery udp :%d: %w", port, err)
	}
	boundPort := conn.LocalAddr().(*net.UDPAddr).Port
	return &discoveryResponder{
		conn: conn,
		port: boundPort,
		info: infoFn,
	}, nil
}

func (d *discoveryResponder) serve(ctx context.Context) {
	buf := make([]byte, 512)
	prefix := []byte(DiscoveryProbePrefix)
	for {
		n, remoteAddr, err := d.conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		if !bytes.HasPrefix(buf[:n], prefix) {
			continue
		}
		resp := d.info()
		if resp.Service == "" {
			resp.Service = "voxrelay"
		}
		payload, err := json.Marshal(resp)
		if err != nil {
			continue
		}
		_, _ = d.conn.WriteToUDP(payload, remoteAddr)
	}
}

func (d *discoveryResponder) close() error {
	if d == nil || d.conn == nil {
		return nil
	}
	return d.conn.Close()
}

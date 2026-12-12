package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/acam-infra/voxrelay/desktop/internal/protocol"
)

func TestServerFullDuplexTCPMode(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	connectedCh := make(chan *SessionInfo, 1)
	uplinkCh := make(chan *protocol.AudioPacket, 8)
	ctrlCh := make(chan *protocol.ControlPayload, 4)
	statsCh := make(chan *protocol.StatsPayload, 4)

	cfg := DefaultServerConfig()
	cfg.TCPAddr = "127.0.0.1:0"
	cfg.UDPAddr = "127.0.0.1:0"
	cfg.PingInterval = 50 * time.Millisecond
	cfg.StatsInterval = 120 * time.Millisecond

	srv := NewServer(cfg, ServerCallbacks{
		OnConnect: func(sess *SessionInfo) {
			connectedCh <- sess
		},
		OnUplinkAudio: func(_ *SessionInfo, pkt *protocol.AudioPacket) {
			uplinkCh <- pkt
		},
		OnControl: func(_ *SessionInfo, ctrl *protocol.ControlPayload) {
			ctrlCh <- ctrl
		},
		OnStats: func(_ *SessionInfo, stats *protocol.StatsPayload) {
			select {
			case statsCh <- stats:
			default:
			}
		},
	})

	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Server.Start failed: %v", err)
	}
	defer func() { _ = srv.Stop() }()

	// Connect simulated Android client in TCP mode.
	conn, err := net.DialTimeout("tcp", srv.TCPAddr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial tcp failed: %v", err)
	}
	defer conn.Close()

	sw := protocol.NewStreamWriter(conn)
	sr := protocol.NewStreamReader(conn)

	helloEnv, err := protocol.NewControlEnvelope(protocol.MsgTypeHello, 1, time.Now().UnixMicro(), protocol.HelloPayload{
		DeviceName:      "TestAndroid-TCP",
		ClientVersion:   "0.1.0",
		MicEnabled:      true,
		SpeakerEnabled:  true,
		SampleRate:      48000,
		MicChannels:     1,
		SpeakerChannels: 2,
		FrameMS:         5,
		Transport:       protocol.TransportTCP,
	})
	if err != nil {
		t.Fatalf("hello envelope: %v", err)
	}
	if err := sw.WriteControl(helloEnv); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	ackFrame, err := sr.ReadFrame()
	if err != nil || ackFrame.Kind != protocol.FrameKindControl || ackFrame.Control.Type != protocol.MsgTypeHelloAck {
		t.Fatalf("expected hello_ack, got frame=%+v err=%v", ackFrame, err)
	}
	var ack protocol.HelloAckPayload
	if err := ackFrame.Control.UnmarshalPayload(&ack); err != nil {
		t.Fatalf("unmarshal hello_ack: %v", err)
	}
	if !ack.Accepted || ack.SessionID == 0 || ack.Transport != protocol.TransportTCP {
		t.Fatalf("unexpected hello_ack: %+v", ack)
	}

	select {
	case info := <-connectedCh:
		if info.SessionID != ack.SessionID || info.DeviceName != "TestAndroid-TCP" {
			t.Fatalf("unexpected OnConnect info: %+v", info)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for OnConnect")
	}

	// Send uplink audio over TCP stream.
	uplinkPayload := bytes.Repeat([]byte{0x10, 0x05}, 240)
	if err := sw.WriteAudio(&protocol.AudioPacket{
		Version:     protocol.ProtocolVersion,
		Flags:       0,
		Channels:    1,
		SessionID:   ack.SessionID,
		Seq:         1,
		TimestampUS: uint64(time.Now().UnixMicro()),
		Payload:     uplinkPayload,
	}); err != nil {
		t.Fatalf("write uplink audio: %v", err)
	}

	select {
	case got := <-uplinkCh:
		if got.Seq != 1 || !bytes.Equal(got.Payload, uplinkPayload) {
			t.Fatalf("uplink audio mismatch: seq=%d len=%d", got.Seq, len(got.Payload))
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for uplink audio")
	}

	// Send control update from client to server.
	ctrlEnv, _ := protocol.NewControlEnvelope(protocol.MsgTypeControl, 2, time.Now().UnixMicro(), protocol.ControlPayload{
		MicEnabled:     true,
		SpeakerEnabled: true,
		MicMuted:       true,
		MicGainDB:      2.5,
		SpeakerVolume:  0.75,
	})
	if err := sw.WriteControl(ctrlEnv); err != nil {
		t.Fatalf("write control: %v", err)
	}
	select {
	case c := <-ctrlCh:
		if !c.MicMuted || c.MicGainDB != 2.5 {
			t.Fatalf("unexpected control payload: %+v", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for control callback")
	}

	// Send DefaultFECGroupSize downlink frames over TCP: FEC must be disabled in TCP mode!
	downlinkPayload := bytes.Repeat([]byte{0x22, 0x01}, 480)
	for i := 0; i < protocol.DefaultFECGroupSize; i++ {
		if err := srv.SendDownlinkPCM(downlinkPayload, 2, uint64(5000*(i+1))); err != nil {
			t.Fatalf("SendDownlinkPCM %d failed: %v", i, err)
		}
	}

	// Read frames on client until we observe all downlink data packets and respond to ping.
	gotDownlinkCount := 0
	gotPing := false
	deadline := time.Now().Add(2 * time.Second)
	for (gotDownlinkCount < protocol.DefaultFECGroupSize || !gotPing) && time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		f, err := sr.ReadFrame()
		if err != nil {
			t.Fatalf("client ReadFrame failed: %v", err)
		}
		if f.Kind == protocol.FrameKindAudio && f.Audio.IsDownlink() {
			if f.Audio.IsFEC() {
				t.Fatalf("unexpected FEC packet in TCP mode")
			}
			if bytes.Equal(f.Audio.Payload, downlinkPayload) {
				gotDownlinkCount++
			}
		} else if f.Kind == protocol.FrameKindControl && f.Control.Type == protocol.MsgTypePing {
			gotPing = true
			var pp protocol.PingPongPayload
			_ = f.Control.UnmarshalPayload(&pp)
			pp.ServerTsUS = time.Now().UnixMicro()
			pongEnv, _ := protocol.NewControlEnvelope(protocol.MsgTypePong, 99, pp.ServerTsUS, pp)
			_ = sw.WriteControl(pongEnv)
		}
	}
	if gotDownlinkCount != protocol.DefaultFECGroupSize {
		t.Fatalf("expected %d downlink audio packets over TCP, got %d", protocol.DefaultFECGroupSize, gotDownlinkCount)
	}
	if !gotPing {
		t.Fatalf("did not receive ping over TCP")
	}

	select {
	case st := <-statsCh:
		if st.UplinkRMS <= 0 {
			t.Fatalf("expected positive uplink RMS in stats, got %+v", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for OnStats")
	}
}

func TestServerFullDuplexUDPModeWithUplinkJitterBufferAndFEC(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	uplinkCh := make(chan *protocol.AudioPacket, 32)

	cfg := DefaultServerConfig()
	cfg.TCPAddr = "127.0.0.1:0"
	cfg.UDPAddr = "127.0.0.1:0"
	cfg.PingInterval = 200 * time.Millisecond
	cfg.StatsInterval = 500 * time.Millisecond

	srv := NewServer(cfg, ServerCallbacks{
		OnUplinkAudio: func(_ *SessionInfo, pkt *protocol.AudioPacket) {
			uplinkCh <- pkt
		},
	})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Server.Start failed: %v", err)
	}
	defer func() { _ = srv.Stop() }()

	// 1. TCP Handshake requesting UDP transport.
	tcpConn, err := net.DialTimeout("tcp", srv.TCPAddr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial tcp: %v", err)
	}
	defer tcpConn.Close()

	sw := protocol.NewStreamWriter(tcpConn)
	sr := protocol.NewStreamReader(tcpConn)

	helloEnv, _ := protocol.NewControlEnvelope(protocol.MsgTypeHello, 1, time.Now().UnixMicro(), protocol.HelloPayload{
		DeviceName:      "TestAndroid-UDP",
		ClientVersion:   "0.1.0",
		MicEnabled:      true,
		SpeakerEnabled:  true,
		SampleRate:      48000,
		MicChannels:     1,
		SpeakerChannels: 2,
		FrameMS:         5,
		Transport:       protocol.TransportUDP,
		UDPPort:         srv.UDPPort(),
	})
	if err := sw.WriteControl(helloEnv); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	ackFrame, err := sr.ReadFrame()
	if err != nil {
		t.Fatalf("read hello_ack: %v", err)
	}
	var ack protocol.HelloAckPayload
	if err := ackFrame.Control.UnmarshalPayload(&ack); err != nil {
		t.Fatalf("unmarshal hello_ack: %v", err)
	}
	if !ack.Accepted || ack.Transport != protocol.TransportUDP || ack.UDPPort != srv.UDPPort() {
		t.Fatalf("unexpected hello_ack: %+v", ack)
	}

	// 2. Open client UDP socket and send a zero-length punch packet so server learns UDP 4-tuple.
	srvUDPAddr, err := net.ResolveUDPAddr("udp", srv.UDPAddr())
	if err != nil {
		t.Fatalf("resolve server udp addr: %v", err)
	}
	udpConn, err := net.DialUDP("udp", nil, srvUDPAddr)
	if err != nil {
		t.Fatalf("dial udp: %v", err)
	}
	defer udpConn.Close()

	punchBytes, err := (&protocol.AudioPacket{
		Version:     protocol.ProtocolVersion,
		Flags:       0,
		Channels:    1,
		SessionID:   ack.SessionID,
		Seq:         0,
		TimestampUS: uint64(time.Now().UnixMicro()),
		Payload:     nil,
	}).Encode()
	if err != nil {
		t.Fatalf("encode punch: %v", err)
	}
	if _, err := udpConn.Write(punchBytes); err != nil {
		t.Fatalf("write punch: %v", err)
	}

	// Wait until server learns the client UDP peer address.
	learned := false
	for i := 0; i < 40; i++ {
		if info := srv.ActiveSession(); info != nil && info.RemoteUDPAddr != "" {
			learned = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !learned {
		t.Fatalf("server did not learn client UDP address from punch packet")
	}

	// 3. Send 8 uplink audio packets (two 4+1 FEC groups) over UDP:
	//    - Group 0 (seq 1..4): send out of order (1, 3, 2, 4) + FEC
	//    - Group 1 (seq 5..8): drop seq 6, send 5, 7, 8 + 4+1 FEC parity
	//    The desktop uplink JitterBuffer must reorder group 0 and recover seq 6 via FEC,
	//    delivering all 8 packets in strict sequence order 1..8!
	ulEnc := protocol.NewFECEncoder(protocol.DefaultFECGroupSize)
	ulPkts := make([]*protocol.AudioPacket, 8)
	var ulFEC []*protocol.AudioPacket
	baseTS := uint64(time.Now().UnixMicro())
	for i := 0; i < 8; i++ {
		payload := bytes.Repeat([]byte{byte(0x20 + i), byte(0x01 + i)}, 240)
		ulPkts[i] = &protocol.AudioPacket{
			Version:     protocol.ProtocolVersion,
			Flags:       0,
			Channels:    1,
			SessionID:   ack.SessionID,
			Seq:         uint32(i + 1),
			TimestampUS: baseTS + uint64(i)*5000,
			Payload:     payload,
		}
		if f := ulEnc.AddPacket(ulPkts[i]); f != nil {
			ulFEC = append(ulFEC, f)
		}
	}
	if len(ulFEC) != 2 {
		t.Fatalf("expected 2 uplink 4+1 FEC packets, got %d", len(ulFEC))
	}

	sendUDP := func(p *protocol.AudioPacket) {
		b, err := p.Encode()
		if err != nil {
			t.Fatalf("encode uplink udp: %v", err)
		}
		if _, err := udpConn.Write(b); err != nil {
			t.Fatalf("write uplink udp: %v", err)
		}
	}

	// Out-of-order group 0, then group 1 with index 5 (seq 6) dropped + FEC parity.
	for _, idx := range []int{0, 2, 1, 3} {
		sendUDP(ulPkts[idx])
	}
	sendUDP(ulFEC[0])
	for _, idx := range []int{4, 6, 7} {
		sendUDP(ulPkts[idx])
	}
	sendUDP(ulFEC[1])

	for wantSeq := uint32(1); wantSeq <= 8; wantSeq++ {
		select {
		case got := <-uplinkCh:
			if got.Seq != wantSeq {
				t.Fatalf("uplink jitter buffer out-of-order: got seq %d, want %d", got.Seq, wantSeq)
			}
			if !bytes.Equal(got.Payload, ulPkts[wantSeq-1].Payload) {
				t.Fatalf("uplink UDP payload mismatch at seq %d", wantSeq)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for uplink UDP audio seq %d", wantSeq)
		}
	}

	// 4. Send 4 downlink audio frames over UDP -> client should receive 4 data packets + 1 FEC packet!
	dlPayload := bytes.Repeat([]byte{0x44, 0x03}, 480)
	for i := 0; i < protocol.DefaultFECGroupSize; i++ {
		if err := srv.SendDownlinkPCM(dlPayload, 2, uint64(5000*(i+1))); err != nil {
			t.Fatalf("SendDownlinkPCM %d failed: %v", i, err)
		}
	}

	buf := make([]byte, protocol.AudioHeaderSize+protocol.MaxAudioPayload)
	dataCount := 0
	fecCount := 0
	_ = udpConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for dataCount < protocol.DefaultFECGroupSize || fecCount < 1 {
		n, err := udpConn.Read(buf)
		if err != nil {
			t.Fatalf("client UDP read failed (data=%d fec=%d): %v", dataCount, fecCount, err)
		}
		pkt, err := protocol.DecodeAudioPacket(buf[:n])
		if err != nil {
			t.Fatalf("decode downlink udp packet: %v", err)
		}
		if pkt.SessionID != ack.SessionID || !pkt.IsDownlink() {
			t.Fatalf("unexpected downlink header: %+v", pkt)
		}
		if pkt.IsFEC() {
			fecCount++
		} else {
			if !bytes.Equal(pkt.Payload, dlPayload) {
				t.Fatalf("downlink payload mismatch at seq %d", pkt.Seq)
			}
			dataCount++
		}
	}
}

func TestServerPongTimeoutDisconnectsDeadClient(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	disconnectedCh := make(chan struct{}, 1)

	cfg := DefaultServerConfig()
	cfg.TCPAddr = "127.0.0.1:0"
	cfg.UDPAddr = "127.0.0.1:0"
	cfg.PingInterval = 30 * time.Millisecond
	cfg.PongTimeout = 120 * time.Millisecond
	cfg.StatsInterval = 500 * time.Millisecond

	srv := NewServer(cfg, ServerCallbacks{
		OnDisconnect: func(_ *SessionInfo, _ error) {
			disconnectedCh <- struct{}{}
		},
	})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Server.Start failed: %v", err)
	}
	defer func() { _ = srv.Stop() }()

	conn, err := net.DialTimeout("tcp", srv.TCPAddr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial tcp: %v", err)
	}
	defer conn.Close()

	sw := protocol.NewStreamWriter(conn)
	sr := protocol.NewStreamReader(conn)
	helloEnv, _ := protocol.NewControlEnvelope(protocol.MsgTypeHello, 1, time.Now().UnixMicro(), protocol.HelloPayload{
		DeviceName: "VanishedClient",
		Transport:  protocol.TransportUDP,
	})
	if err := sw.WriteControl(helloEnv); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	if _, err := sr.ReadFrame(); err != nil {
		t.Fatalf("read hello_ack: %v", err)
	}

	// Client intentionally never sends pong; server must disconnect it promptly.
	select {
	case <-disconnectedCh:
	case <-time.After(1 * time.Second):
		t.Fatalf("expected dead client to be disconnected after pong timeout")
	}
}

func TestADBHelperParsingAndCommands(t *testing.T) {
	var recorded [][]string
	var cleanupHasDeadline bool
	h := &ADBHelper{
		adbPath: "/usr/bin/adb",
		execFn: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			cmd := append([]string{name}, args...)
			recorded = append(recorded, cmd)
			if len(args) >= 1 && args[0] == "devices" {
				return []byte("List of devices attached\n" +
					"emulator-5554          device product:sdk_gphone64_arm64 model:sdk_gphone64_arm64 device:emu64a transport_id:1\n" +
					"R58M12345AB            device usb:1-1 product:oriole model:Pixel_6 device:oriole transport_id:2\n"), nil
			}
			if len(args) >= 4 && args[2] == "reverse" && args[3] == "--remove" {
				_, cleanupHasDeadline = ctx.Deadline()
			}
			return []byte("19554\n"), nil
		},
	}

	serial, cleanup, err := h.SetupTunnel(context.Background(), "", protocol.DefaultTCPPort)
	if err != nil {
		t.Fatalf("SetupTunnel failed: %v", err)
	}
	if serial != "R58M12345AB" {
		t.Fatalf("expected physical usb device R58M12345AB over emulator, got %q", serial)
	}
	if err := cleanup(); err != nil {
		t.Fatalf("cleanup failed: %v", err)
	}
	if !cleanupHasDeadline {
		t.Fatalf("expected cleanup context to carry a timeout deadline")
	}

	if len(recorded) != 3 {
		t.Fatalf("expected 3 adb invocations, got %d: %+v", len(recorded), recorded)
	}
	if got := strings.Join(recorded[1][1:], " "); got != "-s R58M12345AB reverse tcp:19554 tcp:19554" {
		t.Fatalf("unexpected reverse command: %q", got)
	}
	if got := strings.Join(recorded[2][1:], " "); got != "-s R58M12345AB reverse --remove tcp:19554" {
		t.Fatalf("unexpected cleanup command: %q", got)
	}
}

func TestADBHelperUnauthorizedDeviceError(t *testing.T) {
	h := &ADBHelper{
		adbPath: "/usr/bin/adb",
		execFn: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if len(args) >= 1 && args[0] == "devices" {
				return []byte("List of devices attached\n" +
					"R58M99999ZZ            unauthorized usb:1-2 transport_id:3\n"), nil
			}
			return nil, nil
		},
	}

	_, _, err := h.SetupTunnel(context.Background(), "", protocol.DefaultTCPPort)
	if !errors.Is(err, ErrADBUnauthorized) {
		t.Fatalf("expected ErrADBUnauthorized, got %v", err)
	}
}

func TestServerStopWithStalledMidHandshakeClient(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := DefaultServerConfig()
	cfg.TCPAddr = "127.0.0.1:0"
	cfg.UDPAddr = "127.0.0.1:0"
	// Use a long handshake timeout so Stop() would visibly hang if in-flight connections were not closed.
	cfg.HandshakeTimeout = 30 * time.Second

	srv := NewServer(cfg, ServerCallbacks{})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Server.Start failed: %v", err)
	}

	// Client 1: connects and stalls before sending any bytes.
	stalledSilent, err := net.DialTimeout("tcp", srv.TCPAddr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial stalledSilent: %v", err)
	}
	defer stalledSilent.Close()

	// Client 2: connects, sends a partial frame magic prefix, and stalls mid-handshake.
	stalledPartial, err := net.DialTimeout("tcp", srv.TCPAddr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial stalledPartial: %v", err)
	}
	defer stalledPartial.Close()
	if _, err := stalledPartial.Write([]byte("VX")); err != nil {
		t.Fatalf("write partial handshake: %v", err)
	}

	// Wait until the server has accepted and registered both in-flight connections.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		srv.mu.RLock()
		count := len(srv.inFlight)
		srv.mu.RUnlock()
		if count == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	srv.mu.RLock()
	inFlightCount := len(srv.inFlight)
	srv.mu.RUnlock()
	if inFlightCount != 2 {
		t.Fatalf("expected 2 in-flight connections before Stop(), got %d", inFlightCount)
	}

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- srv.Stop()
	}()

	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Server.Stop returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Server.Stop hung waiting on stalled mid-handshake TCP clients")
	}

	srv.mu.RLock()
	remaining := len(srv.inFlight)
	srv.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("expected 0 in-flight connections after Stop(), got %d", remaining)
	}

	// Both stalled clients should observe EOF / connection closed promptly.
	buf := make([]byte, 1)
	for name, c := range map[string]net.Conn{"stalledSilent": stalledSilent, "stalledPartial": stalledPartial} {
		_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		if _, err := c.Read(buf); err == nil {
			t.Fatalf("expected %s to be closed by Server.Stop()", name)
		}
	}
}


func TestServerUDPDiscoveryResponderAndGracefulDegradation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Pick an unused UDP port by briefly binding :0.
	probeSock, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("allocate free udp port: %v", err)
	}
	discPort := probeSock.LocalAddr().(*net.UDPAddr).Port
	_ = probeSock.Close()

	cfg := DefaultServerConfig()
	cfg.TCPAddr = "127.0.0.1:0"
	cfg.UDPAddr = "127.0.0.1:0"
	cfg.ServerName = "VoxRelay-TestHost"
	cfg.DiscoveryPort = discPort
	cfg.DisableBluetooth = true

	srv := NewServer(cfg, ServerCallbacks{})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Server.Start failed: %v", err)
	}
	defer func() { _ = srv.Stop() }()

	if srv.DiscoveryPort() != discPort {
		t.Fatalf("expected DiscoveryPort()=%d, got %d", discPort, srv.DiscoveryPort())
	}
	if srv.BluetoothListening() {
		t.Fatalf("expected BluetoothListening()=false when DisableBluetooth=true")
	}

	// Send discovery probe and verify JSON response.
	client, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: discPort})
	if err != nil {
		t.Fatalf("dial discovery udp: %v", err)
	}
	defer client.Close()

	// Unrelated payload must be ignored.
	if _, err := client.Write([]byte("NOT_VOXRELAY")); err != nil {
		t.Fatalf("write unrelated probe: %v", err)
	}
	buf := make([]byte, 512)
	_ = client.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if n, err := client.Read(buf); err == nil {
		t.Fatalf("expected no reply for unrelated probe, got %q", string(buf[:n]))
	}

	// Valid VOXRELAY_DISCOVER probe must receive JSON metadata.
	if _, err := client.Write([]byte(DiscoveryProbePrefix + " v1")); err != nil {
		t.Fatalf("write discovery probe: %v", err)
	}
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := client.Read(buf)
	if err != nil {
		t.Fatalf("read discovery response: %v", err)
	}

	var resp DiscoveryResponse
	if err := json.Unmarshal(buf[:n], &resp); err != nil {
		t.Fatalf("unmarshal discovery response %q: %v", string(buf[:n]), err)
	}
	if resp.Service != "voxrelay" {
		t.Fatalf("expected service=voxrelay, got %q", resp.Service)
	}
	if resp.Hostname != "VoxRelay-TestHost" {
		t.Fatalf("expected hostname=VoxRelay-TestHost, got %q", resp.Hostname)
	}
	if resp.TCPPort != srv.TCPPort() || resp.UDPPort != srv.UDPPort() {
		t.Fatalf("port mismatch: got tcp=%d udp=%d, want tcp=%d udp=%d", resp.TCPPort, resp.UDPPort, srv.TCPPort(), srv.UDPPort())
	}
	if resp.Bluetooth {
		t.Fatalf("expected bluetooth=false, got true")
	}

	// Start a second server targeting the SAME discovery port: Start() must degrade gracefully.
	cfg2 := DefaultServerConfig()
	cfg2.TCPAddr = "127.0.0.1:0"
	cfg2.UDPAddr = "127.0.0.1:0"
	cfg2.DiscoveryPort = discPort
	cfg2.DisableBluetooth = true

	srv2 := NewServer(cfg2, ServerCallbacks{})
	if err := srv2.Start(ctx); err != nil {
		t.Fatalf("second Server.Start should degrade gracefully when discovery port is in use, got: %v", err)
	}
	defer func() { _ = srv2.Stop() }()
	if srv2.DiscoveryPort() != 0 {
		t.Fatalf("expected second server DiscoveryPort()=0 on bind conflict, got %d", srv2.DiscoveryPort())
	}

	// Verify DisableDiscovery=true skips binding discovery port.
	cfg3 := DefaultServerConfig()
	cfg3.TCPAddr = "127.0.0.1:0"
	cfg3.UDPAddr = "127.0.0.1:0"
	cfg3.DisableDiscovery = true
	cfg3.DisableBluetooth = true
	srv3 := NewServer(cfg3, ServerCallbacks{})
	if err := srv3.Start(ctx); err != nil {
		t.Fatalf("Server.Start with DisableDiscovery failed: %v", err)
	}
	defer func() { _ = srv3.Stop() }()
	if srv3.DiscoveryPort() != 0 {
		t.Fatalf("expected DiscoveryPort()=0 when DisableDiscovery=true, got %d", srv3.DiscoveryPort())
	}
}

func TestServerWiFiDirectTransportHandshakeAndUDPFEC(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := DefaultServerConfig()
	cfg.TCPAddr = "127.0.0.1:0"
	cfg.UDPAddr = "127.0.0.1:0"
	cfg.DisableDiscovery = true
	cfg.DisableBluetooth = true

	srv := NewServer(cfg, ServerCallbacks{})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Server.Start failed: %v", err)
	}
	defer func() { _ = srv.Stop() }()

	tcpConn, err := net.DialTimeout("tcp", srv.TCPAddr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial tcp: %v", err)
	}
	defer tcpConn.Close()

	sw := protocol.NewStreamWriter(tcpConn)
	sr := protocol.NewStreamReader(tcpConn)

	helloEnv, _ := protocol.NewControlEnvelope(protocol.MsgTypeHello, 1, time.Now().UnixMicro(), protocol.HelloPayload{
		DeviceName:      "TestAndroid-WiFiDirect",
		ClientVersion:   "0.2.0",
		MicEnabled:      true,
		SpeakerEnabled:  true,
		SampleRate:      48000,
		MicChannels:     1,
		SpeakerChannels: 2,
		FrameMS:         5,
		Transport:       protocol.TransportWiFiDirect,
		UDPPort:         srv.UDPPort(),
	})
	if err := sw.WriteControl(helloEnv); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	ackFrame, err := sr.ReadFrame()
	if err != nil {
		t.Fatalf("read hello_ack: %v", err)
	}
	var ack protocol.HelloAckPayload
	if err := ackFrame.Control.UnmarshalPayload(&ack); err != nil {
		t.Fatalf("unmarshal hello_ack: %v", err)
	}
	if !ack.Accepted || ack.Transport != protocol.TransportWiFiDirect || ack.UDPPort != srv.UDPPort() {
		t.Fatalf("unexpected wifi_direct hello_ack: %+v", ack)
	}

	// Punch UDP peer and verify downlink sends UDP audio + 4+1 FEC parity packet.
	srvUDPAddr, err := net.ResolveUDPAddr("udp", srv.UDPAddr())
	if err != nil {
		t.Fatalf("resolve udp: %v", err)
	}
	udpConn, err := net.DialUDP("udp", nil, srvUDPAddr)
	if err != nil {
		t.Fatalf("dial udp: %v", err)
	}
	defer udpConn.Close()

	punch, _ := (&protocol.AudioPacket{
		Version:   protocol.ProtocolVersion,
		Channels:  1,
		SessionID: ack.SessionID,
	}).Encode()
	if _, err := udpConn.Write(punch); err != nil {
		t.Fatalf("write punch: %v", err)
	}

	learned := false
	for i := 0; i < 40; i++ {
		if info := srv.ActiveSession(); info != nil && info.RemoteUDPAddr != "" {
			if info.Transport != protocol.TransportWiFiDirect {
				t.Fatalf("expected session transport %q, got %q", protocol.TransportWiFiDirect, info.Transport)
			}
			learned = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !learned {
		t.Fatalf("server did not learn UDP peer for wifi_direct session")
	}

	dlPayload := bytes.Repeat([]byte{0x33, 0x02}, 480)
	for i := 0; i < protocol.DefaultFECGroupSize; i++ {
		if err := srv.SendDownlinkPCM(dlPayload, 2, uint64(5000*(i+1))); err != nil {
			t.Fatalf("SendDownlinkPCM %d: %v", i, err)
		}
	}

	buf := make([]byte, protocol.AudioHeaderSize+protocol.MaxAudioPayload)
	dataCount, fecCount := 0, 0
	_ = udpConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for dataCount < protocol.DefaultFECGroupSize || fecCount < 1 {
		n, err := udpConn.Read(buf)
		if err != nil {
			t.Fatalf("read wifi_direct downlink udp (data=%d fec=%d): %v", dataCount, fecCount, err)
		}
		pkt, err := protocol.DecodeAudioPacket(buf[:n])
		if err != nil {
			t.Fatalf("decode downlink: %v", err)
		}
		if pkt.IsFEC() {
			fecCount++
		} else {
			dataCount++
		}
	}
}

func TestServerBluetoothTransportHandshakeReliableStreamNoFEC(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	uplinkCh := make(chan *protocol.AudioPacket, 4)

	cfg := DefaultServerConfig()
	cfg.TCPAddr = "127.0.0.1:0"
	cfg.UDPAddr = "127.0.0.1:0"
	cfg.DisableDiscovery = true
	// Leave DisableBluetooth=false to verify graceful degradation on non-Windows / headless hosts.

	srv := NewServer(cfg, ServerCallbacks{
		OnUplinkAudio: func(_ *SessionInfo, pkt *protocol.AudioPacket) {
			uplinkCh <- pkt
		},
	})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Server.Start failed: %v", err)
	}
	defer func() { _ = srv.Stop() }()

	conn, err := net.DialTimeout("tcp", srv.TCPAddr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial tcp: %v", err)
	}
	defer conn.Close()

	sw := protocol.NewStreamWriter(conn)
	sr := protocol.NewStreamReader(conn)

	helloEnv, _ := protocol.NewControlEnvelope(protocol.MsgTypeHello, 1, time.Now().UnixMicro(), protocol.HelloPayload{
		DeviceName:      "TestAndroid-BT",
		ClientVersion:   "0.2.0",
		MicEnabled:      true,
		SpeakerEnabled:  true,
		SampleRate:      48000,
		MicChannels:     1,
		SpeakerChannels: 2,
		FrameMS:         5,
		Transport:       protocol.TransportBluetooth,
	})
	if err := sw.WriteControl(helloEnv); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	ackFrame, err := sr.ReadFrame()
	if err != nil {
		t.Fatalf("read hello_ack: %v", err)
	}
	var ack protocol.HelloAckPayload
	if err := ackFrame.Control.UnmarshalPayload(&ack); err != nil {
		t.Fatalf("unmarshal hello_ack: %v", err)
	}
	if !ack.Accepted || ack.Transport != protocol.TransportBluetooth {
		t.Fatalf("unexpected bluetooth hello_ack: %+v", ack)
	}

	// Send uplink audio over reliable stream.
	ulPayload := bytes.Repeat([]byte{0x12, 0x34}, 240)
	if err := sw.WriteAudio(&protocol.AudioPacket{
		Version:     protocol.ProtocolVersion,
		Flags:       0,
		Channels:    1,
		SessionID:   ack.SessionID,
		Seq:         1,
		TimestampUS: uint64(time.Now().UnixMicro()),
		Payload:     ulPayload,
	}); err != nil {
		t.Fatalf("write uplink audio: %v", err)
	}
	select {
	case got := <-uplinkCh:
		if got.Seq != 1 || !bytes.Equal(got.Payload, ulPayload) {
			t.Fatalf("uplink mismatch: seq=%d", got.Seq)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for bluetooth uplink audio")
	}

	// Send DefaultFECGroupSize downlink frames: must travel over stream with FEC disabled.
	dlPayload := bytes.Repeat([]byte{0x55, 0x01}, 480)
	for i := 0; i < protocol.DefaultFECGroupSize; i++ {
		if err := srv.SendDownlinkPCM(dlPayload, 2, uint64(5000*(i+1))); err != nil {
			t.Fatalf("SendDownlinkPCM %d: %v", i, err)
		}
	}

	gotData := 0
	deadline := time.Now().Add(2 * time.Second)
	for gotData < protocol.DefaultFECGroupSize && time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		f, err := sr.ReadFrame()
		if err != nil {
			t.Fatalf("read downlink stream frame: %v", err)
		}
		if f.Kind == protocol.FrameKindAudio && f.Audio.IsDownlink() {
			if f.Audio.IsFEC() {
				t.Fatalf("unexpected FEC packet in bluetooth reliable stream mode")
			}
			if bytes.Equal(f.Audio.Payload, dlPayload) {
				gotData++
			}
		}
	}
	if gotData != protocol.DefaultFECGroupSize {
		t.Fatalf("expected %d downlink frames in bluetooth mode, got %d", protocol.DefaultFECGroupSize, gotData)
	}
}

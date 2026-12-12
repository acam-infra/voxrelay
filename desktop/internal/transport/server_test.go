package transport

import (
	"bytes"
	"context"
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

	// Send downlink audio from server to client over TCP.
	downlinkPayload := bytes.Repeat([]byte{0x22, 0x01}, 480)
	if err := srv.SendDownlinkPCM(downlinkPayload, 2, uint64(time.Now().UnixMicro())); err != nil {
		t.Fatalf("SendDownlinkPCM failed: %v", err)
	}

	// Read frames on client until we observe the downlink audio packet and respond to ping.
	gotDownlink := false
	gotPing := false
	deadline := time.Now().Add(2 * time.Second)
	for (!gotDownlink || !gotPing) && time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		f, err := sr.ReadFrame()
		if err != nil {
			t.Fatalf("client ReadFrame failed: %v", err)
		}
		if f.Kind == protocol.FrameKindAudio && f.Audio.IsDownlink() && !f.Audio.IsFEC() {
			if bytes.Equal(f.Audio.Payload, downlinkPayload) {
				gotDownlink = true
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
	if !gotDownlink {
		t.Fatalf("did not receive downlink audio over TCP")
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

func TestServerFullDuplexUDPMode(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	uplinkCh := make(chan *protocol.AudioPacket, 16)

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

	// 3. Send uplink audio over UDP.
	uplinkPayload := bytes.Repeat([]byte{0x33, 0x02}, 240)
	uplinkBytes, _ := (&protocol.AudioPacket{
		Version:     protocol.ProtocolVersion,
		Flags:       0,
		Channels:    1,
		SessionID:   ack.SessionID,
		Seq:         1,
		TimestampUS: uint64(time.Now().UnixMicro()),
		Payload:     uplinkPayload,
	}).Encode()
	if _, err := udpConn.Write(uplinkBytes); err != nil {
		t.Fatalf("write uplink udp: %v", err)
	}

	select {
	case got := <-uplinkCh:
		if got.Seq != 1 || !bytes.Equal(got.Payload, uplinkPayload) {
			t.Fatalf("uplink UDP mismatch: seq=%d len=%d", got.Seq, len(got.Payload))
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for uplink UDP audio")
	}

	// 4. Send 12 downlink audio frames over UDP -> client should receive 12 data packets + 1 FEC packet!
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

func TestADBHelperParsingAndCommands(t *testing.T) {
	var recorded [][]string
	h := &ADBHelper{
		adbPath: "/usr/bin/adb",
		execFn: func(_ context.Context, name string, args ...string) ([]byte, error) {
			cmd := append([]string{name}, args...)
			recorded = append(recorded, cmd)
			if len(args) >= 1 && args[0] == "devices" {
				return []byte("List of devices attached\n" +
					"emulator-5554          offline\n" +
					"R58M12345AB            device usb:1-1 product:oriole model:Pixel_6 device:oriole transport_id:2\n"), nil
			}
			return []byte("19554\n"), nil
		},
	}

	serial, cleanup, err := h.SetupTunnel(context.Background(), "", protocol.DefaultTCPPort)
	if err != nil {
		t.Fatalf("SetupTunnel failed: %v", err)
	}
	if serial != "R58M12345AB" {
		t.Fatalf("expected online serial R58M12345AB, got %q", serial)
	}
	if err := cleanup(); err != nil {
		t.Fatalf("cleanup failed: %v", err)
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

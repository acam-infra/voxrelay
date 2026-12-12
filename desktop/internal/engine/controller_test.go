package engine

import (
	"context"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acam-infra/voxrelay/desktop/internal/audio"
	"github.com/acam-infra/voxrelay/desktop/internal/protocol"
	"github.com/acam-infra/voxrelay/desktop/internal/transport"
)

type mockAudioEngine struct {
	mu              sync.Mutex
	devices         []audio.DeviceInfo
	loopbackRunning bool
	loopbackStarts  int
	loopbackStops   int
	virtMicRunning  bool
	virtMicStarts   int
	virtMicStops    int
	micGainSetCount int
	lastMicGainDB   float64
	micMuted        bool
	spkMuted        bool
	uplinkRMS       atomic.Uint64
	downlinkRMS     atomic.Uint64
	rmsPollCalls    atomic.Int32
	onLoopbackPCM   func([]byte)
	lastWrittenPCM  []byte
}

func (m *mockAudioEngine) ListRenderDevices() ([]audio.DeviceInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]audio.DeviceInfo(nil), m.devices...), nil
}

func (m *mockAudioEngine) StartLoopback(deviceID string, onPCM16 func([]byte)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loopbackRunning = true
	m.loopbackStarts++
	m.onLoopbackPCM = onPCM16
	return nil
}

func (m *mockAudioEngine) StopLoopback() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loopbackRunning = false
	m.loopbackStops++
}

func (m *mockAudioEngine) StartVirtualMicOutput(deviceID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.virtMicRunning = true
	m.virtMicStarts++
	return nil
}

func (m *mockAudioEngine) StopVirtualMicOutput() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.virtMicRunning = false
	m.virtMicStops++
}

func (m *mockAudioEngine) WriteUplinkPCM(pcm16 []byte, channels int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastWrittenPCM = append([]byte(nil), pcm16...)
}

func (m *mockAudioEngine) SetMicGainDB(db float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.micGainSetCount++
	m.lastMicGainDB = db
}

func (m *mockAudioEngine) SetMicMuted(muted bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.micMuted = muted
}

func (m *mockAudioEngine) SetSpeakerMuted(muted bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.spkMuted = muted
}

func (m *mockAudioEngine) UplinkRMS() float64 {
	m.rmsPollCalls.Add(1)
	return math.Float64frombits(m.uplinkRMS.Load())
}

func (m *mockAudioEngine) DownlinkRMS() float64 {
	m.rmsPollCalls.Add(1)
	return math.Float64frombits(m.downlinkRMS.Load())
}

func (m *mockAudioEngine) Close() error {
	m.StopLoopback()
	m.StopVirtualMicOutput()
	return nil
}

func reserveFreePorts(t *testing.T) (int, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve tcp port: %v", err)
	}
	tcpPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve udp port: %v", err)
	}
	udpPort := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()
	return tcpPort, udpPort
}

func TestDefaultLoopbackExcludesVirtualMic(t *testing.T) {
	eng := &mockAudioEngine{
		devices: []audio.DeviceInfo{
			{ID: "vmic-1", Name: "Speakers (Steam Streaming Microphone)", IsDefault: true, IsVirtualMic: true},
			{ID: "spk-1", Name: "Speakers (Realtek Audio)", IsDefault: false, IsVirtualMic: false},
		},
	}
	ctrl := NewController(DefaultConfig(), eng)
	defer ctrl.Close()

	snap := ctrl.Snapshot()
	if snap.LoopbackDeviceID != "spk-1" {
		t.Fatalf("expected non-virtual-mic loopback spk-1, got %q (%s)", snap.LoopbackDeviceID, snap.LoopbackDeviceName)
	}
	if snap.VirtualMicDeviceID != "vmic-1" {
		t.Fatalf("expected virtual mic vmic-1, got %q", snap.VirtualMicDeviceID)
	}
}

func TestReconnectSessionIDGuard(t *testing.T) {
	eng := &mockAudioEngine{}
	ctrl := NewController(DefaultConfig(), eng)
	defer ctrl.Close()

	sess1 := &transport.SessionInfo{SessionID: 101, DeviceName: "Phone-1", Transport: "udp"}
	sess2 := &transport.SessionInfo{SessionID: 202, DeviceName: "Phone-2", Transport: "tcp"}

	ctrl.handleConnect(sess1)
	if snap := ctrl.Snapshot(); !snap.Connected || snap.SessionID != 101 {
		t.Fatalf("expected session 101 connected, got %+v", snap)
	}

	// Reconnect replaces session 101 with 202.
	ctrl.handleConnect(sess2)
	// Stale disconnect from session 101 must be ignored.
	ctrl.handleDisconnect(sess1, nil)

	snap := ctrl.Snapshot()
	if !snap.Connected || snap.SessionID != 202 || snap.DeviceName != "Phone-2" {
		t.Fatalf("stale disconnect clobbered active session 202: %+v", snap)
	}

	// Matching disconnect clears session 202 and stops audio streams.
	ctrl.handleDisconnect(sess2, nil)
	snap = ctrl.Snapshot()
	if snap.Connected || snap.SessionID != 0 {
		t.Fatalf("expected disconnect to clear session 202, got %+v", snap)
	}
}

func TestIdleStreamGatingZeroStreamsBeforeConnectAndStopOnDisconnect(t *testing.T) {
	eng := &mockAudioEngine{
		devices: []audio.DeviceInfo{
			{ID: "spk-1", Name: "Speakers (Realtek Audio)", IsDefault: true},
			{ID: "vmic-1", Name: "CABLE Input (VB-Audio Virtual Cable)", IsVirtualMic: true},
		},
	}
	tcpPort, udpPort := reserveFreePorts(t)
	cfg := DefaultConfig()
	cfg.TCPPort = tcpPort
	cfg.UDPPort = udpPort

	ctrl := NewController(cfg, eng)
	defer ctrl.Close()

	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// 0 streams opened before any client connects.
	eng.mu.Lock()
	if eng.loopbackStarts != 0 || eng.virtMicStarts != 0 || eng.loopbackRunning || eng.virtMicRunning {
		eng.mu.Unlock()
		t.Fatalf("expected 0 audio streams opened while idle, got loopbackStarts=%d virtMicStarts=%d", eng.loopbackStarts, eng.virtMicStarts)
	}
	eng.mu.Unlock()

	// Switching devices or toggling enables while disconnected must still keep 0 streams open.
	if err := ctrl.SetLoopbackDevice("spk-1"); err != nil {
		t.Fatalf("SetLoopbackDevice failed: %v", err)
	}
	if err := ctrl.SetVirtualMicDevice("vmic-1"); err != nil {
		t.Fatalf("SetVirtualMicDevice failed: %v", err)
	}
	ctrl.SetSpeakerEnabled(true)
	ctrl.SetMicEnabled(false) // disable mic before connect

	eng.mu.Lock()
	if eng.loopbackStarts != 0 || eng.virtMicStarts != 0 {
		eng.mu.Unlock()
		t.Fatalf("expected 0 streams started while disconnected, got loopbackStarts=%d virtMicStarts=%d", eng.loopbackStarts, eng.virtMicStarts)
	}
	eng.mu.Unlock()

	// Connect client: only enabled direction (speaker loopback) must start.
	sess := &transport.SessionInfo{SessionID: 42, DeviceName: "Pixel", Transport: "udp"}
	ctrl.handleConnect(sess)

	eng.mu.Lock()
	if !eng.loopbackRunning || eng.loopbackStarts != 1 {
		eng.mu.Unlock()
		t.Fatalf("expected loopback started on connect, running=%v starts=%d", eng.loopbackRunning, eng.loopbackStarts)
	}
	if eng.virtMicRunning || eng.virtMicStarts != 0 {
		eng.mu.Unlock()
		t.Fatalf("expected disabled virtual mic to stay stopped on connect, running=%v starts=%d", eng.virtMicRunning, eng.virtMicStarts)
	}
	eng.mu.Unlock()

	// Re-enable mic while connected -> virtual mic starts.
	ctrl.SetMicEnabled(true)
	eng.mu.Lock()
	if !eng.virtMicRunning || eng.virtMicStarts != 1 {
		eng.mu.Unlock()
		t.Fatalf("expected virtual mic started when enabled while connected, running=%v starts=%d", eng.virtMicRunning, eng.virtMicStarts)
	}
	eng.mu.Unlock()

	// Disconnect client: both streams must stop.
	ctrl.handleDisconnect(sess, nil)
	eng.mu.Lock()
	if eng.loopbackRunning || eng.virtMicRunning {
		eng.mu.Unlock()
		t.Fatalf("expected both streams stopped on disconnect, loopback=%v virtMic=%v", eng.loopbackRunning, eng.virtMicRunning)
	}
	eng.mu.Unlock()
}

func TestAudioStreamsStopWhenDisabledAndRestartWhenEnabled(t *testing.T) {
	eng := &mockAudioEngine{}
	ctrl := NewController(DefaultConfig(), eng)
	defer ctrl.Close()

	sess := &transport.SessionInfo{SessionID: 77, DeviceName: "Pixel", Transport: "udp"}
	ctrl.handleConnect(sess)

	// Remote control disables both while connected.
	ctrl.handleControl(sess, &protocol.ControlPayload{
		MicEnabled:     false,
		SpeakerEnabled: false,
	})

	eng.mu.Lock()
	if eng.virtMicRunning || eng.loopbackRunning {
		eng.mu.Unlock()
		t.Fatalf("expected streams stopped when remotely disabled, virtMic=%v loopback=%v", eng.virtMicRunning, eng.loopbackRunning)
	}
	eng.mu.Unlock()

	// Remote control re-enables both while connected.
	ctrl.handleControl(sess, &protocol.ControlPayload{
		MicEnabled:     true,
		SpeakerEnabled: true,
		MicGainDB:      25.0, // clamped to 18
		SpeakerVolume:  0.0,  // valid 0.0 must be accepted
	})

	eng.mu.Lock()
	if !eng.virtMicRunning || !eng.loopbackRunning {
		eng.mu.Unlock()
		t.Fatalf("expected streams restarted on handleControl enable")
	}
	if eng.micGainSetCount != 0 {
		eng.mu.Unlock()
		t.Fatalf("desktop engine must not multiply mic gain (Android owns DSP), got %d calls", eng.micGainSetCount)
	}
	eng.mu.Unlock()

	snap := ctrl.Snapshot()
	if snap.MicGainDB != 18.0 {
		t.Fatalf("expected MicGainDB clamped to 18.0, got %f", snap.MicGainDB)
	}
	if snap.SpeakerVolume != 0.0 {
		t.Fatalf("expected SpeakerVolume 0.0 accepted, got %f", snap.SpeakerVolume)
	}

	// Verify upper & lower clamp boundaries.
	ctrl.SetMicGainDB(-50.0)
	ctrl.SetSpeakerVolume(3.0)
	snap = ctrl.Snapshot()
	if snap.MicGainDB != -12.0 {
		t.Fatalf("expected MicGainDB clamped to -12.0, got %f", snap.MicGainDB)
	}
	if snap.SpeakerVolume != 1.5 {
		t.Fatalf("expected SpeakerVolume clamped to 1.5, got %f", snap.SpeakerVolume)
	}
}

func TestRMSPollLoopZeroIdleWakeupsWhenDisconnected(t *testing.T) {
	eng := &mockAudioEngine{}
	// Even with non-zero RMS values, disconnected rmsPollLoop must not poll or emit.
	eng.uplinkRMS.Store(math.Float64bits(0.5))
	eng.downlinkRMS.Store(math.Float64bits(0.5))

	ctrl := NewController(DefaultConfig(), eng)
	defer ctrl.Close()

	var emissions atomic.Int32
	ctrl.SetOnStateChange(func(s Snapshot) {
		emissions.Add(1)
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go ctrl.rmsPollLoop(ctx, done)

	time.Sleep(350 * time.Millisecond)
	cancel()
	<-done

	if got := emissions.Load(); got != 0 {
		t.Fatalf("expected 0 idle emissions when disconnected, got %d", got)
	}
	if polls := eng.rmsPollCalls.Load(); polls != 0 {
		t.Fatalf("expected 0 RMS engine polls when disconnected, got %d", polls)
	}
}

func TestNonBlockingDownlinkWriterDropOldest(t *testing.T) {
	eng := &mockAudioEngine{}
	ctrl := NewController(DefaultConfig(), eng)
	defer ctrl.Close()

	firstStarted := make(chan struct{})
	releaseSend := make(chan struct{})

	var sentMu sync.Mutex
	var sentIDs []byte
	var firstOnce sync.Once

	ctrl.downlinkSendHook = func(pcm []byte, channels uint8, tsUS uint64) error {
		firstOnce.Do(func() {
			close(firstStarted)
			<-releaseSend
		})
		sentMu.Lock()
		if len(pcm) > 0 {
			sentIDs = append(sentIDs, pcm[0])
		}
		sentMu.Unlock()
		return nil
	}

	sess := &transport.SessionInfo{SessionID: 99, DeviceName: "SlowTCPPhone", Transport: "tcp"}
	ctrl.handleConnect(sess)

	// Send frame 0 and wait until the writer goroutine is blocked inside sendFn.
	scratch := make([]byte, 16)
	scratch[0] = 0
	ctrl.handleDownlinkPCM(scratch)
	select {
	case <-firstStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for downlink writer to receive first frame")
	}

	// Push 19 more frames while writer is blocked; handleDownlinkPCM must never block.
	start := time.Now()
	for i := byte(1); i <= 19; i++ {
		scratch[0] = i // mutate shared scratch buffer like WASAPI does
		ctrl.handleDownlinkPCM(scratch)
	}
	elapsed := time.Since(start)
	if elapsed > 50*time.Millisecond {
		t.Fatalf("handleDownlinkPCM blocked on slow writer: took %v", elapsed)
	}

	// Unblock writer and let queued frames drain.
	close(releaseSend)

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		sentMu.Lock()
		n := len(sentIDs)
		sentMu.Unlock()
		if n >= 1+downlinkQueueCapacity {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	ctrl.handleDisconnect(sess, nil)

	sentMu.Lock()
	got := append([]byte(nil), sentIDs...)
	sentMu.Unlock()

	// Expect frame 0 (in flight) + newest 8 frames (12..19) after drop-oldest eviction.
	want := []byte{0, 12, 13, 14, 15, 16, 17, 18, 19}
	if len(got) != len(want) {
		t.Fatalf("expected %d delivered frames %v, got %d frames %v", len(want), want, len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("frame[%d]: want %d, got %d (full=%v)", i, want[i], got[i], got)
		}
	}
}

func TestLocalPrivacyMuteAndDisableAuthority(t *testing.T) {
	eng := &mockAudioEngine{}
	ctrl := NewController(DefaultConfig(), eng)
	defer ctrl.Close()

	// User locally disables and mutes mic on desktop.
	ctrl.SetMicEnabled(false)
	ctrl.SetMicMuted(true)

	sess := &transport.SessionInfo{SessionID: 55, DeviceName: "Phone", Transport: "udp"}
	ctrl.handleConnect(sess)

	// Incoming remote control tries to enable and unmute mic while adjusting speaker volume.
	ctrl.handleControl(sess, &protocol.ControlPayload{
		MicEnabled:     true,
		SpeakerEnabled: true,
		MicMuted:       false,
		SpeakerMuted:   false,
		MicGainDB:      6.0,
		SpeakerVolume:  0.75,
	})

	snap := ctrl.Snapshot()
	if snap.MicEnabled {
		t.Fatalf("remote control overwrote localMicDisabled=true")
	}
	if !snap.MicMuted {
		t.Fatalf("remote control overwrote localMicMuted=true")
	}
	if snap.SpeakerVolume != 0.75 {
		t.Fatalf("expected non-mic control field SpeakerVolume=0.75 applied, got %f", snap.SpeakerVolume)
	}

	eng.mu.Lock()
	if eng.virtMicRunning {
		eng.mu.Unlock()
		t.Fatalf("virtual mic stream must not start while locally disabled")
	}
	if !eng.micMuted {
		eng.mu.Unlock()
		t.Fatalf("audio engine mic must remain muted while locally muted")
	}
	eng.mu.Unlock()

	// Uplink audio must be dropped while locally disabled/muted.
	ctrl.handleUplinkAudio(sess, &protocol.AudioPacket{
		SessionID: sess.SessionID,
		Channels:  1,
		Payload:   []byte{1, 2, 3, 4},
	})
	eng.mu.Lock()
	if len(eng.lastWrittenPCM) != 0 {
		eng.mu.Unlock()
		t.Fatalf("expected uplink PCM dropped while locally muted/disabled, got %d bytes", len(eng.lastWrittenPCM))
	}
	eng.mu.Unlock()

	// Desktop explicitly re-enables and unmutes mic.
	ctrl.SetMicEnabled(true)
	ctrl.SetMicMuted(false)

	// Now peer mutes mic from Android; desktop adjusts speaker volume -> peer mute must be preserved.
	ctrl.handleControl(sess, &protocol.ControlPayload{
		MicEnabled:     true,
		SpeakerEnabled: true,
		MicMuted:       true,
		SpeakerMuted:   false,
		SpeakerVolume:  0.75,
	})
	ctrl.SetSpeakerVolume(0.5)

	snap = ctrl.Snapshot()
	if !snap.MicMuted {
		t.Fatalf("expected peer MicMuted=true preserved across unrelated desktop control update")
	}
	if snap.SpeakerVolume != 0.5 {
		t.Fatalf("expected SpeakerVolume=0.5, got %f", snap.SpeakerVolume)
	}
}

type mockBTStatusProvider struct {
	listening bool
}

func (m mockBTStatusProvider) BluetoothListening() bool {
	return m.listening
}

func TestClassifyIPv4AddrsSeparatesLANAndWiFiDirect(t *testing.T) {
	input := []net.IP{
		nil,
		net.ParseIP("127.0.0.1"),
		net.ParseIP("169.254.10.2"),
		net.ParseIP("fe80::1"),
		net.ParseIP("2001:db8::1"),
		net.ParseIP("192.168.1.42"),
		net.ParseIP("192.168.49.1"),
		net.ParseIP("10.0.0.5"),
		net.ParseIP("192.168.137.1"),
		net.ParseIP("192.168.1.42"),  // duplicate LAN
		net.ParseIP("192.168.137.1"), // duplicate hotspot
	}

	lanIPs, wdIPs := classifyIPv4Addrs(input)
	wantLAN := []string{"192.168.1.42", "10.0.0.5"}
	wantWD := []string{"192.168.49.1", "192.168.137.1"}

	if len(lanIPs) != len(wantLAN) {
		t.Fatalf("lanIPs: want %v, got %v", wantLAN, lanIPs)
	}
	for i := range wantLAN {
		if lanIPs[i] != wantLAN[i] {
			t.Fatalf("lanIPs[%d]: want %q, got %q", i, wantLAN[i], lanIPs[i])
		}
	}
	if len(wdIPs) != len(wantWD) {
		t.Fatalf("wifiDirectIPs: want %v, got %v", wantWD, wdIPs)
	}
	for i := range wantWD {
		if wdIPs[i] != wantWD[i] {
			t.Fatalf("wifiDirectIPs[%d]: want %q, got %q", i, wantWD[i], wdIPs[i])
		}
	}
}

func TestBluetoothStatusProviderHelper(t *testing.T) {
	if bluetoothListeningFrom(nil) {
		t.Fatalf("expected nil provider to return false")
	}
	if bluetoothListeningFrom(struct{}{}) {
		t.Fatalf("expected non-provider to return false")
	}
	if bluetoothListeningFrom(mockBTStatusProvider{listening: false}) {
		t.Fatalf("expected listening=false provider to return false")
	}
	if !bluetoothListeningFrom(mockBTStatusProvider{listening: true}) {
		t.Fatalf("expected listening=true provider to return true")
	}
}

func TestSnapshotClonesWiFiDirectIPs(t *testing.T) {
	eng := &mockAudioEngine{}
	ctrl := NewController(DefaultConfig(), eng)
	defer ctrl.Close()

	ctrl.mu.Lock()
	ctrl.snap.WiFiDirectIPs = []string{"192.168.137.1"}
	ctrl.mu.Unlock()

	snap := ctrl.Snapshot()
	if len(snap.WiFiDirectIPs) != 1 || snap.WiFiDirectIPs[0] != "192.168.137.1" {
		t.Fatalf("unexpected WiFiDirectIPs: %v", snap.WiFiDirectIPs)
	}
	snap.WiFiDirectIPs[0] = "0.0.0.0"

	snap2 := ctrl.Snapshot()
	if len(snap2.WiFiDirectIPs) != 1 || snap2.WiFiDirectIPs[0] != "192.168.137.1" {
		t.Fatalf("mutating snapshot slice altered controller state: %v", snap2.WiFiDirectIPs)
	}
}

package engine

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acam-infra/voxrelay/desktop/internal/audio"
	"github.com/acam-infra/voxrelay/desktop/internal/protocol"
	"github.com/acam-infra/voxrelay/desktop/internal/transport"
)

type mockAudioEngine struct {
	mu               sync.Mutex
	devices          []audio.DeviceInfo
	loopbackRunning  bool
	loopbackStarts   int
	loopbackStops    int
	virtMicRunning   bool
	virtMicStarts    int
	virtMicStops     int
	micGainSetCount  int
	lastMicGainDB    float64
	micMuted         bool
	spkMuted         bool
	uplinkRMS        atomic.Uint64
	downlinkRMS      atomic.Uint64
	onLoopbackPCM    func([]byte)
	lastWrittenPCM   []byte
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

func (m *mockAudioEngine) UplinkRMS() float64   { return 0 }
func (m *mockAudioEngine) DownlinkRMS() float64 { return 0 }

func (m *mockAudioEngine) Close() error {
	m.StopLoopback()
	m.StopVirtualMicOutput()
	return nil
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

	// Matching disconnect clears session 202.
	ctrl.handleDisconnect(sess2, nil)
	snap = ctrl.Snapshot()
	if snap.Connected || snap.SessionID != 0 {
		t.Fatalf("expected disconnect to clear session 202, got %+v", snap)
	}
}

func TestAudioStreamsStopWhenDisabledAndRestartWhenEnabled(t *testing.T) {
	eng := &mockAudioEngine{}
	cfg := DefaultConfig()
	cfg.TCPPort = 0
	cfg.UDPPort = 0
	ctrl := NewController(cfg, eng)
	defer ctrl.Close()

	// Manually mark running to test local and remote toggles without binding fixed ports.
	ctrl.mu.Lock()
	ctrl.snap.Running = true
	ctrl.mu.Unlock()

	ctrl.SetMicEnabled(false)
	ctrl.SetSpeakerEnabled(false)

	eng.mu.Lock()
	if eng.virtMicStops != 1 || eng.loopbackStops != 1 {
		eng.mu.Unlock()
		t.Fatalf("expected 1 stop each, got virtMicStops=%d loopbackStops=%d", eng.virtMicStops, eng.loopbackStops)
	}
	eng.mu.Unlock()

	// Remote control re-enables both while running.
	ctrl.handleControl(nil, &protocol.ControlPayload{
		MicEnabled:     true,
		SpeakerEnabled: true,
		MicGainDB:      25.0,  // clamped to 18
		SpeakerVolume:  0.0,   // valid 0.0 must be accepted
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
		t.Fatalf("expected 0 idle emissions when disconnected and RMS unchanged, got %d", got)
	}
}

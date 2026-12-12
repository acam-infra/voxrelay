//go:build !windows

package audio

import (
	"math"
	"sync"
	"sync/atomic"
)

// StubEngine is a non-Windows AudioEngine implementation used for tests and cross-platform builds.
type StubEngine struct {
	mu              sync.Mutex
	closed          bool
	micGainBits     atomic.Uint64
	micMuted        atomic.Bool
	spkMuted        atomic.Bool
	uplinkRMS       atomic.Uint64
	downlinkRMS     atomic.Uint64
	loopbackID      string
	loopbackRunning bool
	virtMicID       string
	virtMicRunning  bool
}

// NewEngine returns the platform AudioEngine implementation.
func NewEngine() AudioEngine {
	return &StubEngine{}
}

func (s *StubEngine) ListRenderDevices() ([]DeviceInfo, error) {
	return []DeviceInfo{
		{
			ID:           "stub-default-speaker",
			Name:         "Default System Speaker (Stub)",
			IsDefault:    true,
			IsVirtualMic: false,
			IsLoopback:   true,
		},
		{
			ID:           "stub-virtual-mic",
			Name:         "Speakers (Steam Streaming Microphone) (Stub)",
			IsDefault:    false,
			IsVirtualMic: true,
			IsLoopback:   true,
		},
	}, nil
}

func (s *StubEngine) StartLoopback(deviceID string, onPCM16 func([]byte)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loopbackID = deviceID
	s.loopbackRunning = true
	_ = onPCM16
	return nil
}

func (s *StubEngine) StopLoopback() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loopbackRunning = false
	s.downlinkRMS.Store(math.Float64bits(0))
}

func (s *StubEngine) StartVirtualMicOutput(deviceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.virtMicID = deviceID
	s.virtMicRunning = true
	return nil
}

func (s *StubEngine) StopVirtualMicOutput() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.virtMicRunning = false
	s.uplinkRMS.Store(math.Float64bits(0))
}

func (s *StubEngine) WriteUplinkPCM(pcm16 []byte, channels int) {
	if len(pcm16) == 0 || s.micMuted.Load() {
		s.uplinkRMS.Store(math.Float64bits(0))
		return
	}
	_ = channels
	samples := PCM16ToF32(pcm16)
	gainDB := math.Float64frombits(s.micGainBits.Load())
	if math.Abs(gainDB) >= 1e-6 {
		ApplyGainAndLimitF32(samples, gainDB)
	}
	s.uplinkRMS.Store(math.Float64bits(ComputeRMSF32(samples)))
}

func (s *StubEngine) SetMicGainDB(db float64) {
	s.micGainBits.Store(math.Float64bits(db))
}

func (s *StubEngine) SetMicMuted(muted bool) {
	s.micMuted.Store(muted)
	if muted {
		s.uplinkRMS.Store(math.Float64bits(0))
	}
}

func (s *StubEngine) SetSpeakerMuted(muted bool) {
	s.spkMuted.Store(muted)
	if muted {
		s.downlinkRMS.Store(math.Float64bits(0))
	}
}

func (s *StubEngine) UplinkRMS() float64 {
	return math.Float64frombits(s.uplinkRMS.Load())
}

func (s *StubEngine) DownlinkRMS() float64 {
	return math.Float64frombits(s.downlinkRMS.Load())
}

func (s *StubEngine) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.loopbackRunning = false
	s.virtMicRunning = false
	s.uplinkRMS.Store(math.Float64bits(0))
	s.downlinkRMS.Store(math.Float64bits(0))
	return nil
}

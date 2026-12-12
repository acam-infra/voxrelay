package protocol

import (
	"math"
	"sync"
	"time"
)

const maxTransitDiffUS = 500_000.0 // +/- 500ms clamp to protect against NTP clock steps.

// JitterConfig configures the adaptive jitter buffer.
type JitterConfig struct {
	FrameDuration time.Duration // Duration of one audio frame (default 5ms).
	MinDelay      time.Duration // Lower bound of adaptive target delay (default 20ms).
	MaxDelay      time.Duration // Upper bound of adaptive target delay (default 60ms).
	InitialDelay  time.Duration // Starting target delay (default 25ms).
	EnableFEC     bool          // Enable integrated XOR FEC recovery (default true).
	MaxCapacity   int           // Maximum buffered packets before dropping oldest (default 128).
}

// DefaultJitterConfig returns the default low-latency jitter buffer configuration (20-60ms).
func DefaultJitterConfig() JitterConfig {
	return JitterConfig{
		FrameDuration: 5 * time.Millisecond,
		MinDelay:      20 * time.Millisecond,
		MaxDelay:      60 * time.Millisecond,
		InitialDelay:  25 * time.Millisecond,
		EnableFEC:     true,
		MaxCapacity:   128,
	}
}

// JitterStats reports packet loss, RFC 3550 jitter, FEC recovery, and buffer state.
type JitterStats struct {
	Received      uint64
	Expected      uint64
	Lost          uint64
	LateDropped   uint64
	Duplicates    uint64
	FECRecovered  uint64
	LossPct       float64
	JitterMS      float64
	TargetDelayMS float64
	BufferedCount int
}

// JitterBuffer is an adaptive playout buffer supporting out-of-order reordering,
// integrated 4+1 XOR FEC recovery, stale packet dropping, and RFC 3550 jitter telemetry.
type JitterBuffer struct {
	mu  sync.Mutex
	cfg JitterConfig

	fec *FECDecoder

	packets     map[uint32]*AudioPacket
	initialized bool
	primed      bool
	baseSeq     uint32
	nextPlaySeq uint32
	highestSeq  uint32

	// RFC 3550 interarrival jitter estimator (in microseconds).
	hasLastTiming bool
	lastArrivalUS int64
	lastPacketTS  uint64
	jitterUS      float64
	targetDelay   time.Duration

	// Telemetry counters.
	received    uint64
	lost        uint64
	lateDropped uint64
	duplicates  uint64
}

// NewJitterBuffer creates a new adaptive jitter buffer with the given configuration.
func NewJitterBuffer(cfg JitterConfig) *JitterBuffer {
	if cfg.FrameDuration <= 0 {
		cfg.FrameDuration = 5 * time.Millisecond
	}
	if cfg.MinDelay <= 0 {
		cfg.MinDelay = 20 * time.Millisecond
	}
	if cfg.MaxDelay < cfg.MinDelay {
		cfg.MaxDelay = 60 * time.Millisecond
		if cfg.MaxDelay < cfg.MinDelay {
			cfg.MaxDelay = cfg.MinDelay
		}
	}
	if cfg.InitialDelay < cfg.MinDelay || cfg.InitialDelay > cfg.MaxDelay {
		cfg.InitialDelay = clampDuration(25*time.Millisecond, cfg.MinDelay, cfg.MaxDelay)
	}
	if cfg.MaxCapacity <= 0 {
		cfg.MaxCapacity = 128
	}

	jb := &JitterBuffer{
		cfg:         cfg,
		packets:     make(map[uint32]*AudioPacket, cfg.MaxCapacity),
		targetDelay: cfg.InitialDelay,
	}
	if cfg.EnableFEC {
		jb.fec = NewFECDecoder()
	}
	return jb
}

// Reset clears all buffered packets, FEC state, and telemetry.
func (jb *JitterBuffer) Reset() {
	jb.mu.Lock()
	defer jb.mu.Unlock()
	clear(jb.packets)
	if jb.fec != nil {
		jb.fec.Reset()
	}
	jb.initialized = false
	jb.primed = false
	jb.hasLastTiming = false
	jb.jitterUS = 0
	jb.targetDelay = jb.cfg.InitialDelay
	jb.received = 0
	jb.lost = 0
	jb.lateDropped = 0
	jb.duplicates = 0
}

// Push inserts an incoming audio or FEC packet using the current wall clock.
func (jb *JitterBuffer) Push(pkt *AudioPacket) {
	jb.PushAt(pkt, time.Now())
}

// PushAt inserts an incoming audio or FEC packet with an explicit arrival timestamp.
func (jb *JitterBuffer) PushAt(pkt *AudioPacket, arrival time.Time) {
	if pkt == nil {
		return
	}
	jb.mu.Lock()
	defer jb.mu.Unlock()

	if pkt.IsFEC() {
		if jb.fec != nil {
			recovered, err := jb.fec.AddFEC(pkt)
			if err == nil {
				for _, rec := range recovered {
					jb.insertDataLocked(rec, false)
				}
			}
		}
		return
	}

	jb.received++
	jb.updateJitterLocked(pkt.TimestampUS, arrival.UnixMicro())
	jb.insertDataLocked(pkt, true)

	if jb.fec != nil {
		recovered := jb.fec.AddData(pkt)
		for _, rec := range recovered {
			jb.insertDataLocked(rec, false)
		}
	}
}

func (jb *JitterBuffer) insertDataLocked(pkt *AudioPacket, isDirect bool) {
	if !jb.initialized {
		jb.initialized = true
		jb.baseSeq = pkt.Seq
		jb.nextPlaySeq = pkt.Seq
		jb.highestSeq = pkt.Seq
	}

	// Drop packets that arrived after their playout slot already passed.
	if seqLess(pkt.Seq, jb.nextPlaySeq) {
		if isDirect {
			jb.lateDropped++
		}
		return
	}

	if _, exists := jb.packets[pkt.Seq]; exists {
		if isDirect {
			jb.duplicates++
		}
		return
	}

	cp := *pkt
	if len(pkt.Payload) > 0 {
		cp.Payload = make([]byte, len(pkt.Payload))
		copy(cp.Payload, pkt.Payload)
	}
	jb.packets[pkt.Seq] = &cp

	if seqLess(jb.highestSeq, pkt.Seq) {
		jb.highestSeq = pkt.Seq
	}

	// Prime once buffered span reaches target delay.
	if !jb.primed {
		targetFrames := jb.targetFramesLocked()
		span := int(int32(jb.highestSeq-jb.nextPlaySeq)) + 1
		if len(jb.packets) >= targetFrames || span >= targetFrames {
			jb.primed = true
		}
	}

	// Enforce upper capacity bound by advancing nextPlaySeq past oldest slots.
	for len(jb.packets) > jb.cfg.MaxCapacity {
		delete(jb.packets, jb.nextPlaySeq)
		jb.nextPlaySeq++
	}
}

func (jb *JitterBuffer) updateJitterLocked(packetTSUS uint64, arrivalUS int64) {
	if !jb.hasLastTiming {
		jb.hasLastTiming = true
		jb.lastArrivalUS = arrivalUS
		jb.lastPacketTS = packetTSUS
		return
	}

	dArrival := float64(arrivalUS - jb.lastArrivalUS)
	dPacket := float64(int64(packetTSUS) - int64(jb.lastPacketTS))
	rawDiff := dArrival - dPacket
	if rawDiff > maxTransitDiffUS {
		rawDiff = maxTransitDiffUS
	} else if rawDiff < -maxTransitDiffUS {
		rawDiff = -maxTransitDiffUS
	}
	transitDiff := math.Abs(rawDiff)

	// RFC 3550 exponential moving average: J = J + (|D| - J) / 16
	jb.jitterUS += (transitDiff - jb.jitterUS) / 16.0

	jb.lastArrivalUS = arrivalUS
	jb.lastPacketTS = packetTSUS

	// Adapt target delay smoothly within [MinDelay, MaxDelay].
	desired := jb.cfg.MinDelay + time.Duration(2.5*jb.jitterUS)*time.Microsecond
	desired = clampDuration(desired, jb.cfg.MinDelay, jb.cfg.MaxDelay)
	if desired > jb.targetDelay {
		// Expand quickly to absorb jitter spikes.
		jb.targetDelay = desired
	} else {
		// Decay gradually to reclaim low latency.
		diff := jb.targetDelay - desired
		jb.targetDelay -= diff / 16
		if jb.targetDelay < jb.cfg.MinDelay {
			jb.targetDelay = jb.cfg.MinDelay
		}
	}
}

func (jb *JitterBuffer) targetFramesLocked() int {
	frames := int(math.Ceil(float64(jb.targetDelay) / float64(jb.cfg.FrameDuration)))
	if frames < 1 {
		return 1
	}
	return frames
}

// Pop returns the next in-order audio packet for playout.
// Returns (nil, false) if the buffer is still priming, empty, or the current sequence slot was lost
// (in which case nextPlaySeq advances by one frame so the caller can output concealment/silence).
func (jb *JitterBuffer) Pop() (*AudioPacket, bool) {
	jb.mu.Lock()
	defer jb.mu.Unlock()

	if !jb.initialized || !jb.primed {
		return nil, false
	}

	// If backlog significantly exceeds MaxDelay, skip forward to bound latency.
	maxFrames := int(math.Ceil(float64(jb.cfg.MaxDelay) / float64(jb.cfg.FrameDuration)))
	if maxFrames < 1 {
		maxFrames = 1
	}
	for int(int32(jb.highestSeq-jb.nextPlaySeq)) > maxFrames+2 && len(jb.packets) > maxFrames {
		if _, ok := jb.packets[jb.nextPlaySeq]; ok {
			delete(jb.packets, jb.nextPlaySeq)
		} else {
			jb.lost++
		}
		jb.nextPlaySeq++
	}

	if pkt, ok := jb.packets[jb.nextPlaySeq]; ok {
		delete(jb.packets, jb.nextPlaySeq)
		jb.nextPlaySeq++
		return pkt, true
	}

	// Current playout slot is missing. If newer packets are already buffered, declare it lost
	// and advance one slot so playout timing remains aligned.
	if len(jb.packets) > 0 && seqLess(jb.nextPlaySeq, jb.highestSeq) {
		jb.lost++
		jb.nextPlaySeq++
		return nil, false
	}

	return nil, false
}

// TargetDelay returns the current adaptive target playout delay.
func (jb *JitterBuffer) TargetDelay() time.Duration {
	jb.mu.Lock()
	defer jb.mu.Unlock()
	return jb.targetDelay
}

// Stats returns a snapshot of jitter buffer telemetry.
func (jb *JitterBuffer) Stats() JitterStats {
	jb.mu.Lock()
	defer jb.mu.Unlock()

	var expected uint64
	if jb.initialized {
		span := int64(int32(jb.highestSeq-jb.baseSeq)) + 1
		if span > 0 {
			expected = uint64(span)
		}
	}

	var fecRecovered uint64
	if jb.fec != nil {
		fecRecovered = jb.fec.RecoveredCount()
	}

	effectiveLost := jb.lost
	if expected > jb.received+fecRecovered {
		gapLost := expected - (jb.received + fecRecovered)
		if gapLost > effectiveLost {
			effectiveLost = gapLost
		}
	}

	var lossPct float64
	if expected > 0 {
		lossPct = (float64(effectiveLost) / float64(expected)) * 100.0
		if lossPct < 0 {
			lossPct = 0
		}
		if lossPct > 100 {
			lossPct = 100
		}
	}

	return JitterStats{
		Received:      jb.received,
		Expected:      expected,
		Lost:          effectiveLost,
		LateDropped:   jb.lateDropped,
		Duplicates:    jb.duplicates,
		FECRecovered:  fecRecovered,
		LossPct:       lossPct,
		JitterMS:      jb.jitterUS / 1000.0,
		TargetDelayMS: float64(jb.targetDelay) / float64(time.Millisecond),
		BufferedCount: len(jb.packets),
	}
}

func seqLess(a, b uint32) bool {
	return int32(a-b) < 0
}

func clampDuration(v, lo, hi time.Duration) time.Duration {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

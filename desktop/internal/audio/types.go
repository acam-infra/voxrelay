package audio

import (
	"encoding/binary"
	"math"
	"strings"
	"sync"
)

const (
	// TargetSampleRate is the canonical VoxRelay Wire Protocol v1 sample rate (48 kHz).
	TargetSampleRate = 48000
	// FrameDurationMS is the canonical VoxRelay frame duration (5 ms).
	FrameDurationMS = 5
	// FrameSamplesPerChannel is the number of frames in one 5 ms chunk at 48 kHz (240).
	FrameSamplesPerChannel = TargetSampleRate * FrameDurationMS / 1000
	// LoopbackChannels is the stereo channel count for PC speaker loopback downlink.
	LoopbackChannels = 2
	// LoopbackFrameBytes is the exact PCM16LE byte size of a 5 ms 48 kHz stereo chunk (960 bytes).
	LoopbackFrameBytes = FrameSamplesPerChannel * LoopbackChannels * 2
)

// DeviceInfo describes an active audio render endpoint suitable for loopback capture
// or virtual microphone playback.
type DeviceInfo struct {
	ID           string
	Name         string
	IsDefault    bool
	IsVirtualMic bool
	IsLoopback   bool
}

// AudioEngine abstracts the platform audio I/O backend (WASAPI on Windows, stub elsewhere).
type AudioEngine interface {
	ListRenderDevices() ([]DeviceInfo, error)
	StartLoopback(deviceID string, onPCM16 func([]byte)) error
	StartVirtualMicOutput(deviceID string) error
	WriteUplinkPCM(pcm16 []byte, channels int)
	SetMicGainDB(db float64)
	SetMicMuted(muted bool)
	SetSpeakerMuted(muted bool)
	UplinkRMS() float64
	DownlinkRMS() float64
	Close() error
}

// IsVirtualMicName reports whether an audio render endpoint friendly name matches a
// known virtual microphone / virtual audio cable render sink.
func IsVirtualMicName(name string) bool {
	lower := strings.ToLower(name)
	patterns := []string{
		"steam streaming microphone",
		"cable input",
		"vb-audio",
		"virtual mic",
		"voicemeeter input",
		"virtual audio",
	}
	for _, p := range patterns {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

// PCM16ToF32 converts little-endian signed 16-bit PCM bytes into normalized float32 samples in [-1.0, 1.0].
func PCM16ToF32(pcm []byte) []float32 {
	n := len(pcm) / 2
	if n == 0 {
		return nil
	}
	out := make([]float32, n)
	PCM16ToF32Into(pcm, out)
	return out
}

// PCM16ToF32Into converts PCM16LE bytes into dst and returns the number of samples written.
func PCM16ToF32Into(pcm []byte, dst []float32) int {
	n := len(pcm) / 2
	if len(dst) < n {
		n = len(dst)
	}
	for i := 0; i < n; i++ {
		s := int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2]))
		dst[i] = float32(s) / 32768.0
	}
	return n
}

// F32ToPCM16 converts normalized float32 samples into little-endian signed 16-bit PCM bytes with clamping.
func F32ToPCM16(samples []float32) []byte {
	if len(samples) == 0 {
		return nil
	}
	out := make([]byte, len(samples)*2)
	F32ToPCM16Into(samples, out)
	return out
}

// F32ToPCM16Into converts float32 samples into dst PCM16LE bytes and returns the number of bytes written.
func F32ToPCM16Into(samples []float32, dst []byte) int {
	n := len(samples)
	if maxN := len(dst) / 2; maxN < n {
		n = maxN
	}
	for i := 0; i < n; i++ {
		s := samples[i]
		if s > 1.0 {
			s = 1.0
		} else if s < -1.0 {
			s = -1.0
		}
		var v int16
		if s >= 1.0 {
			v = 32767
		} else if s <= -1.0 {
			v = -32768
		} else {
			v = int16(math.Round(float64(s) * 32767.0))
		}
		binary.LittleEndian.PutUint16(dst[i*2:i*2+2], uint16(v))
	}
	return n * 2
}

// MonoToStereoF32 duplicates each mono sample into interleaved left/right stereo pairs.
func MonoToStereoF32(mono []float32) []float32 {
	if len(mono) == 0 {
		return nil
	}
	out := make([]float32, len(mono)*2)
	for i, s := range mono {
		out[i*2] = s
		out[i*2+1] = s
	}
	return out
}

// StereoToMonoF32 downmixes interleaved stereo float32 samples to mono by averaging L and R.
func StereoToMonoF32(stereo []float32) []float32 {
	frames := len(stereo) / 2
	if frames == 0 {
		return nil
	}
	out := make([]float32, frames)
	for i := 0; i < frames; i++ {
		out[i] = 0.5 * (stereo[i*2] + stereo[i*2+1])
	}
	return out
}

// AdaptChannelsF32 converts interleaved float32 samples from srcCh channels to dstCh channels.
func AdaptChannelsF32(samples []float32, srcCh, dstCh int) []float32 {
	if len(samples) == 0 || srcCh <= 0 || dstCh <= 0 {
		return nil
	}
	if srcCh == dstCh {
		out := make([]float32, len(samples))
		copy(out, samples)
		return out
	}
	if srcCh == 1 && dstCh == 2 {
		return MonoToStereoF32(samples)
	}
	if srcCh == 2 && dstCh == 1 {
		return StereoToMonoF32(samples)
	}
	frames := len(samples) / srcCh
	if frames == 0 {
		return nil
	}
	out := make([]float32, frames*dstCh)
	for f := 0; f < frames; f++ {
		srcBase := f * srcCh
		dstBase := f * dstCh
		if srcCh == 1 {
			v := samples[srcBase]
			for c := 0; c < dstCh; c++ {
				out[dstBase+c] = v
			}
			continue
		}
		if dstCh == 1 {
			var sum float32
			for c := 0; c < srcCh; c++ {
				sum += samples[srcBase+c]
			}
			out[dstBase] = sum / float32(srcCh)
			continue
		}
		for c := 0; c < dstCh; c++ {
			if c < srcCh {
				out[dstBase+c] = samples[srcBase+c]
			} else {
				// Copy front L/R or silence for extra surround channels.
				out[dstBase+c] = 0
			}
		}
	}
	return out
}

// ResampleLinearF32 performs stateless linear interpolation resampling on interleaved float32 samples.
func ResampleLinearF32(samples []float32, channels, srcRate, dstRate int) []float32 {
	if len(samples) == 0 || channels <= 0 || srcRate <= 0 || dstRate <= 0 {
		return nil
	}
	if srcRate == dstRate {
		out := make([]float32, len(samples))
		copy(out, samples)
		return out
	}
	srcFrames := len(samples) / channels
	if srcFrames == 0 {
		return nil
	}
	dstFrames := int(math.Round(float64(srcFrames) * float64(dstRate) / float64(srcRate)))
	if dstFrames <= 0 {
		return nil
	}
	out := make([]float32, dstFrames*channels)
	ratio := float64(srcRate) / float64(dstRate)
	for i := 0; i < dstFrames; i++ {
		srcPos := float64(i) * ratio
		idx0 := int(srcPos)
		frac := float32(srcPos - float64(idx0))
		if idx0 >= srcFrames-1 {
			idx0 = srcFrames - 1
			frac = 0
		}
		idx1 := idx0 + 1
		if idx1 >= srcFrames {
			idx1 = srcFrames - 1
		}
		for c := 0; c < channels; c++ {
			s0 := samples[idx0*channels+c]
			s1 := samples[idx1*channels+c]
			out[i*channels+c] = s0 + (s1-s0)*frac
		}
	}
	return out
}

// LinearResampler performs continuous, stateful linear interpolation resampling across
// streaming audio chunks without boundary clicks.
type LinearResampler struct {
	channels int
	srcRate  int
	dstRate  int
	ratio    float64
	phase    float64
	prev     []float32
	hasPrev  bool
}

// NewLinearResampler creates a streaming linear resampler for interleaved float32 audio.
func NewLinearResampler(channels, srcRate, dstRate int) *LinearResampler {
	if channels <= 0 {
		channels = 1
	}
	if srcRate <= 0 {
		srcRate = TargetSampleRate
	}
	if dstRate <= 0 {
		dstRate = TargetSampleRate
	}
	return &LinearResampler{
		channels: channels,
		srcRate:  srcRate,
		dstRate:  dstRate,
		ratio:    float64(srcRate) / float64(dstRate),
		prev:     make([]float32, channels),
	}
}

// Process resamples an interleaved float32 input chunk and returns the resampled output chunk.
func (r *LinearResampler) Process(in []float32) []float32 {
	if len(in) == 0 {
		return nil
	}
	if r.srcRate == r.dstRate {
		out := make([]float32, len(in))
		copy(out, in)
		return out
	}
	srcFrames := len(in) / r.channels
	if srcFrames == 0 {
		return nil
	}

	// Build a virtual sequence where index -1 is r.prev (if available) and 0..srcFrames-1 is in.
	estOut := int(math.Ceil(float64(srcFrames)/r.ratio)) + 2
	out := make([]float32, 0, estOut*r.channels)

	pos := r.phase
	for pos < float64(srcFrames) {
		idx0 := int(math.Floor(pos))
		frac := float32(pos - float64(idx0))
		idx1 := idx0 + 1
		if idx1 >= srcFrames {
			// Hold fractional phase for the next chunk so interpolation uses the real next sample.
			break
		}
		for c := 0; c < r.channels; c++ {
			var s0 float32
			if idx0 < 0 {
				if r.hasPrev {
					s0 = r.prev[c]
				} else {
					s0 = in[c]
				}
			} else {
				s0 = in[idx0*r.channels+c]
			}
			s1 := in[idx1*r.channels+c]
			out = append(out, s0+(s1-s0)*frac)
		}
		pos += r.ratio
	}

	// Save last frame of current chunk as prev for next chunk and shift phase.
	copy(r.prev, in[(srcFrames-1)*r.channels:srcFrames*r.channels])
	r.hasPrev = true
	r.phase = pos - float64(srcFrames)
	return out
}

// DBToLinear converts a gain in decibels to a linear amplitude multiplier.
func DBToLinear(db float64) float64 {
	return math.Pow(10.0, db/20.0)
}

// SoftLimitF32 applies a smooth soft-knee peak limiter keeping output strictly inside [-1.0, 1.0].
// Signals below threshold (0.85) pass linearly with zero distortion.
func SoftLimitF32(x float32) float32 {
	const threshold = 0.85
	const headroom = 1.0 - threshold
	absX := float32(math.Abs(float64(x)))
	if absX <= threshold {
		return x
	}
	excess := float64(absX-threshold) / headroom
	limited := threshold + headroom*math.Tanh(excess)
	if x < 0 {
		return -float32(limited)
	}
	return float32(limited)
}

// ApplyGainAndLimitF32 applies dB gain followed by soft-knee peak limiting in place.
func ApplyGainAndLimitF32(samples []float32, gainDB float64) {
	gain := float32(DBToLinear(gainDB))
	for i, s := range samples {
		samples[i] = SoftLimitF32(s * gain)
	}
}

// ScalePCM16InPlace scales signed 16-bit PCM samples in place by a linear factor with clamping.
func ScalePCM16InPlace(pcm []byte, gain float64) {
	if math.Abs(gain-1.0) < 1e-6 {
		return
	}
	n := len(pcm) / 2
	for i := 0; i < n; i++ {
		s := float64(int16(binary.LittleEndian.Uint16(pcm[i*2:i*2+2]))) * gain
		if s > 32767 {
			s = 32767
		} else if s < -32768 {
			s = -32768
		}
		binary.LittleEndian.PutUint16(pcm[i*2:i*2+2], uint16(int16(math.Round(s))))
	}
}

// ComputeRMSF32 computes the normalized RMS amplitude in [0.0, 1.0] for float32 samples.
func ComputeRMSF32(samples []float32) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sumSq float64
	for _, s := range samples {
		v := float64(s)
		sumSq += v * v
	}
	rms := math.Sqrt(sumSq / float64(len(samples)))
	if rms > 1.0 {
		rms = 1.0
	}
	return rms
}

// ComputeRMSPCM16 computes the normalized RMS amplitude in [0.0, 1.0] for PCM16LE bytes.
func ComputeRMSPCM16(pcm []byte) float64 {
	n := len(pcm) / 2
	if n == 0 {
		return 0
	}
	var sumSq float64
	for i := 0; i < n*2; i += 2 {
		s := int16(binary.LittleEndian.Uint16(pcm[i : i+2]))
		v := float64(s) / 32768.0
		sumSq += v * v
	}
	rms := math.Sqrt(sumSq / float64(n))
	if rms > 1.0 {
		rms = 1.0
	}
	return rms
}

// FloatRingBuffer is a thread-safe bounded ring buffer for interleaved float32 audio samples.
// On overflow it drops the oldest samples to keep end-to-end latency strictly bounded.
type FloatRingBuffer struct {
	mu    sync.Mutex
	buf   []float32
	head  int
	count int
}

// NewFloatRingBuffer creates a ring buffer with capacity samples.
func NewFloatRingBuffer(capacity int) *FloatRingBuffer {
	if capacity <= 0 {
		capacity = 4096
	}
	return &FloatRingBuffer{
		buf: make([]float32, capacity),
	}
}

// Write appends samples into the ring buffer, discarding oldest samples if full.
func (rb *FloatRingBuffer) Write(samples []float32) {
	if len(samples) == 0 {
		return
	}
	rb.mu.Lock()
	defer rb.mu.Unlock()

	capLen := len(rb.buf)
	if len(samples) >= capLen {
		// Keep only the newest capLen samples.
		copy(rb.buf, samples[len(samples)-capLen:])
		rb.head = 0
		rb.count = capLen
		return
	}

	overflow := rb.count + len(samples) - capLen
	if overflow > 0 {
		rb.head = (rb.head + overflow) % capLen
		rb.count -= overflow
	}

	tail := (rb.head + rb.count) % capLen
	first := capLen - tail
	if first > len(samples) {
		first = len(samples)
	}
	copy(rb.buf[tail:tail+first], samples[:first])
	if rem := len(samples) - first; rem > 0 {
		copy(rb.buf[0:rem], samples[first:])
	}
	rb.count += len(samples)
}

// Read copies up to len(dst) available samples into dst and returns the number of samples read.
func (rb *FloatRingBuffer) Read(dst []float32) int {
	if len(dst) == 0 {
		return 0
	}
	rb.mu.Lock()
	defer rb.mu.Unlock()

	n := rb.count
	if len(dst) < n {
		n = len(dst)
	}
	if n == 0 {
		return 0
	}

	capLen := len(rb.buf)
	first := capLen - rb.head
	if first > n {
		first = n
	}
	copy(dst[:first], rb.buf[rb.head:rb.head+first])
	if rem := n - first; rem > 0 {
		copy(dst[first:n], rb.buf[0:rem])
	}
	rb.head = (rb.head + n) % capLen
	rb.count -= n
	return n
}

// Clear empties the ring buffer.
func (rb *FloatRingBuffer) Clear() {
	rb.mu.Lock()
	rb.head = 0
	rb.count = 0
	rb.mu.Unlock()
}

// Len returns the current number of buffered samples.
func (rb *FloatRingBuffer) Len() int {
	rb.mu.Lock()
	n := rb.count
	rb.mu.Unlock()
	return n
}

package audio

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestPCM16AndF32RoundTrip(t *testing.T) {
	input := []float32{-1.0, -0.5, 0.0, 0.25, 0.5, 0.9999, 1.5, -1.5}
	pcm := F32ToPCM16(input)
	if len(pcm) != len(input)*2 {
		t.Fatalf("expected %d bytes, got %d", len(input)*2, len(pcm))
	}

	// Verify clamping on +1.5 and -1.5.
	posClip := int16(binary.LittleEndian.Uint16(pcm[12:14]))
	negClip := int16(binary.LittleEndian.Uint16(pcm[14:16]))
	if posClip != 32767 {
		t.Fatalf("expected +32767 clamp, got %d", posClip)
	}
	if negClip != -32768 {
		t.Fatalf("expected -32768 clamp, got %d", negClip)
	}

	back := PCM16ToF32(pcm)
	if len(back) != len(input) {
		t.Fatalf("expected %d samples, got %d", len(input), len(back))
	}
	for i := 0; i < 6; i++ {
		if math.Abs(float64(back[i]-input[i])) > 1e-3 {
			t.Fatalf("sample %d mismatch: in=%f out=%f", i, input[i], back[i])
		}
	}
}

func TestMonoStereoAndChannelAdaptation(t *testing.T) {
	mono := []float32{0.1, -0.2, 0.5}
	stereo := MonoToStereoF32(mono)
	expectedStereo := []float32{0.1, 0.1, -0.2, -0.2, 0.5, 0.5}
	if len(stereo) != len(expectedStereo) {
		t.Fatalf("expected %d stereo samples, got %d", len(expectedStereo), len(stereo))
	}
	for i := range expectedStereo {
		if stereo[i] != expectedStereo[i] {
			t.Fatalf("stereo[%d] = %f, want %f", i, stereo[i], expectedStereo[i])
		}
	}

	down := StereoToMonoF32([]float32{0.2, 0.6, -0.4, 0.4})
	if len(down) != 2 || math.Abs(float64(down[0]-0.4)) > 1e-6 || math.Abs(float64(down[1])) > 1e-6 {
		t.Fatalf("unexpected stereo->mono result: %v", down)
	}

	// 4-channel to stereo takes front L/R.
	quad := []float32{0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8}
	front := AdaptChannelsF32(quad, 4, 2)
	if len(front) != 4 || front[0] != 0.1 || front[1] != 0.2 || front[2] != 0.5 || front[3] != 0.6 {
		t.Fatalf("unexpected 4->2 adaptation: %v", front)
	}
}

func TestResampleLinearF32(t *testing.T) {
	// Identity rate.
	src := []float32{0.1, 0.2, 0.3, 0.4}
	same := ResampleLinearF32(src, 2, 48000, 48000)
	if len(same) != len(src) {
		t.Fatalf("expected same length %d, got %d", len(src), len(same))
	}

	// 44.1 kHz -> 48 kHz mono 100 ms chunk (4410 -> 4800 samples).
	in441 := make([]float32, 4410)
	for i := range in441 {
		in441[i] = float32(math.Sin(2 * math.Pi * 440.0 * float64(i) / 44100.0))
	}
	out48 := ResampleLinearF32(in441, 1, 44100, 48000)
	if len(out48) != 4800 {
		t.Fatalf("expected 4800 samples, got %d", len(out48))
	}
	rmsIn := ComputeRMSF32(in441)
	rmsOut := ComputeRMSF32(out48)
	if math.Abs(rmsIn-rmsOut) > 0.02 {
		t.Fatalf("RMS drifted too much after resampling: in=%f out=%f", rmsIn, rmsOut)
	}

	// Streaming LinearResampler across multiple chunks (44100 -> 48000 stereo).
	rs := NewLinearResampler(2, 44100, 48000)
	totalOut := 0
	for chunk := 0; chunk < 10; chunk++ {
		buf := make([]float32, 441*2)
		for f := 0; f < 441; f++ {
			idx := chunk*441 + f
			v := float32(math.Sin(2 * math.Pi * 1000.0 * float64(idx) / 44100.0))
			buf[f*2] = v
			buf[f*2+1] = v
		}
		res := rs.Process(buf)
		totalOut += len(res) / 2
	}
	// 10 * 10ms = 100ms -> ~4800 frames (allow +/- 2 frames for held fractional boundary).
	if totalOut < 4797 || totalOut > 4802 {
		t.Fatalf("streaming resampler produced %d frames, expected ~4800", totalOut)
	}
}

func TestGainAndSoftLimiter(t *testing.T) {
	if math.Abs(DBToLinear(0)-1.0) > 1e-6 {
		t.Fatalf("0 dB should be 1.0")
	}
	if math.Abs(DBToLinear(6.0206)-2.0) > 1e-3 {
		t.Fatalf("+6 dB should be ~2.0, got %f", DBToLinear(6.0206))
	}

	// Below knee (0.85) passes untouched.
	if v := SoftLimitF32(0.5); v != 0.5 {
		t.Fatalf("expected linear passthrough below knee, got %f", v)
	}
	if v := SoftLimitF32(-0.5); v != -0.5 {
		t.Fatalf("expected linear passthrough below knee, got %f", v)
	}

	// High gain boost must remain strictly within [-1.0, 1.0].
	samples := []float32{0.25, -0.25, 0.8, -0.8, 1.0, -1.0}
	ApplyGainAndLimitF32(samples, 18.0) // ~7.94x boost
	for i, s := range samples {
		if s > 1.0 || s < -1.0 {
			t.Fatalf("sample %d exceeded [-1, 1]: %f", i, s)
		}
		if math.Abs(float64(s)) < 0.85 {
			t.Fatalf("expected boosted sample %d to be >= 0.85, got %f", i, s)
		}
	}
}

func TestComputeRMS(t *testing.T) {
	// Silence.
	if rms := ComputeRMSF32(make([]float32, 240)); rms != 0 {
		t.Fatalf("expected 0 RMS for silence, got %f", rms)
	}

	// Constant 0.5 DC.
	dc := make([]float32, 240)
	for i := range dc {
		dc[i] = 0.5
	}
	if rms := ComputeRMSF32(dc); math.Abs(rms-0.5) > 1e-6 {
		t.Fatalf("expected 0.5 RMS, got %f", rms)
	}

	// Full-scale sine wave -> RMS = 1/sqrt(2) ~= 0.7071.
	sine := make([]float32, 4800)
	for i := range sine {
		sine[i] = float32(math.Sin(2 * math.Pi * 1000.0 * float64(i) / 48000.0))
	}
	rmsF32 := ComputeRMSF32(sine)
	if math.Abs(rmsF32-math.Sqrt2/2.0) > 1e-3 {
		t.Fatalf("expected ~0.7071 RMS for sine, got %f", rmsF32)
	}

	pcm := F32ToPCM16(sine)
	rmsPCM := ComputeRMSPCM16(pcm)
	if math.Abs(rmsPCM-rmsF32) > 1e-3 {
		t.Fatalf("PCM16 RMS (%f) differed from F32 RMS (%f)", rmsPCM, rmsF32)
	}
}

func TestIsVirtualMicName(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"Speakers (Steam Streaming Microphone)", true},
		{"CABLE Input (VB-Audio Virtual Cable)", true},
		{"VoiceMeeter Input (VB-Audio VoiceMeeter VAIO)", true},
		{"VoxRelay Virtual Mic", true},
		{"Speakers (Realtek(R) Audio)", false},
		{"Headphones (Sony WH-1000XM5)", false},
	}
	for _, tc := range cases {
		if got := IsVirtualMicName(tc.name); got != tc.want {
			t.Errorf("IsVirtualMicName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestFloatRingBuffer(t *testing.T) {
	rb := NewFloatRingBuffer(6)
	rb.Write([]float32{1, 2, 3, 4})
	if rb.Len() != 4 {
		t.Fatalf("expected len 4, got %d", rb.Len())
	}

	// Overflow by 2 drops oldest {1, 2}.
	rb.Write([]float32{5, 6, 7, 8})
	if rb.Len() != 6 {
		t.Fatalf("expected len 6, got %d", rb.Len())
	}

	out := make([]float32, 6)
	n := rb.Read(out)
	if n != 6 {
		t.Fatalf("expected 6 read, got %d", n)
	}
	want := []float32{3, 4, 5, 6, 7, 8}
	for i := range want {
		if out[i] != want[i] {
			t.Fatalf("out[%d] = %f, want %f", i, out[i], want[i])
		}
	}
	if rb.Len() != 0 {
		t.Fatalf("expected empty buffer, got %d", rb.Len())
	}
}

func TestMultiFormatPCMCodecRoundTrip(t *testing.T) {
	input := []float32{-1.0, -0.5, -0.125, 0.0, 0.125, 0.5, 0.999}
	formats := []struct {
		name string
		fmt  SampleFormat
		tol  float64
	}{
		{"I16", SampleFormatI16, 1e-3},
		{"I24", SampleFormatI24, 1e-5},
		{"I32", SampleFormatI32, 1e-6},
		{"F32", SampleFormatF32, 1e-6},
	}

	for _, tc := range formats {
		t.Run(tc.name, func(t *testing.T) {
			raw := make([]byte, len(input)*tc.fmt.BytesPerSample())
			EncodeF32ToSamples(input, raw, tc.fmt)

			decoded := make([]float32, len(input))
			n := DecodeSamplesToF32Into(raw, len(input), 1, tc.fmt, decoded)
			if n != len(input) {
				t.Fatalf("decoded %d samples, want %d", n, len(input))
			}
			for i := range input {
				if math.Abs(float64(decoded[i]-input[i])) > tc.tol {
					t.Fatalf("sample %d mismatch: got %f, want %f (tol %g)", i, decoded[i], input[i], tc.tol)
				}
			}
		})
	}
}

func TestScratchBufferReuseHelpers(t *testing.T) {
	dst := make([]float32, 0, 16)
	out := AdaptChannelsF32Into([]float32{0.2, 0.4}, 1, 2, dst)
	if len(out) != 4 || cap(out) != 16 {
		t.Fatalf("expected reused buffer len=4 cap=16, got len=%d cap=%d", len(out), cap(out))
	}

	rs := NewLinearResampler(2, 48000, 48000)
	rsDst := make([]float32, 0, 16)
	rsOut := rs.ProcessInto(out, rsDst)
	if len(rsOut) != 4 || cap(rsOut) != 16 {
		t.Fatalf("expected reused resampler buffer len=4 cap=16, got len=%d cap=%d", len(rsOut), cap(rsOut))
	}
}

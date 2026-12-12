//go:build windows

package audio

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/go-ole/go-ole"
	"github.com/moutend/go-wca/pkg/wca"
)

const (
	// 40 ms stereo @ 48 kHz = 1920 stereo frames = 3840 float32 samples.
	uplinkRingCapacitySamples = (TargetSampleRate * 40 / 1000) * 2
)

// WASAPIEngine implements AudioEngine using pure-Go Windows Core Audio (WASAPI)
// via github.com/moutend/go-wca and github.com/go-ole/go-ole (zero CGO).
type WASAPIEngine struct {
	mu sync.Mutex

	loopbackStop chan struct{}
	loopbackDone chan struct{}

	renderStop chan struct{}
	renderDone chan struct{}

	uplinkRing *FloatRingBuffer

	micGainBits atomic.Uint64
	micMuted    atomic.Bool
	spkMuted    atomic.Bool
	uplinkRMS   atomic.Uint64
	downlinkRMS atomic.Uint64
}

// NewEngine returns the Windows WASAPI AudioEngine implementation.
func NewEngine() AudioEngine {
	return &WASAPIEngine{
		uplinkRing: NewFloatRingBuffer(uplinkRingCapacitySamples),
	}
}

// initCOM initializes COM in multithreaded mode on the current locked OS thread.
func initCOM() (func(), error) {
	err := ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED)
	if err != nil {
		var oleErr *ole.OleError
		if errors.As(err, &oleErr) {
			code := oleErr.Code()
			// S_FALSE (0x1) means COM was already initialized with this apartment.
			if code == 0x00000001 {
				return func() { ole.CoUninitialize() }, nil
			}
			// RPC_E_CHANGED_MODE (0x80010106) means thread already has an apartment;
			// do not call CoUninitialize in that case.
			if code == 0x80010106 {
				return func() {}, nil
			}
		}
		return nil, fmt.Errorf("wasapi: CoInitializeEx failed: %w", err)
	}
	return func() { ole.CoUninitialize() }, nil
}

// ListRenderDevices enumerates all active Windows WASAPI render endpoints.
// Runs on a dedicated MTA-initialized OS thread so it is safe to call from UI threads.
func (e *WASAPIEngine) ListRenderDevices() ([]DeviceInfo, error) {
	type result struct {
		devices []DeviceInfo
		err     error
	}
	ch := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		cleanup, err := initCOM()
		if err != nil {
			ch <- result{err: err}
			return
		}
		defer cleanup()

		devices, err := enumerateRenderDevicesCOM()
		ch <- result{devices: devices, err: err}
	}()
	res := <-ch
	return res.devices, res.err
}

func enumerateRenderDevicesCOM() ([]DeviceInfo, error) {
	var mmde *wca.IMMDeviceEnumerator
	if err := wca.CoCreateInstance(
		wca.CLSID_MMDeviceEnumerator,
		0,
		wca.CLSCTX_ALL,
		wca.IID_IMMDeviceEnumerator,
		&mmde,
	); err != nil {
		return nil, fmt.Errorf("wasapi: CoCreateInstance(MMDeviceEnumerator): %w", err)
	}
	defer mmde.Release()

	var defaultID string
	var defaultDev *wca.IMMDevice
	if err := mmde.GetDefaultAudioEndpoint(wca.ERender, wca.EConsole, &defaultDev); err == nil && defaultDev != nil {
		_ = defaultDev.GetId(&defaultID)
		defaultDev.Release()
	}

	var dc *wca.IMMDeviceCollection
	if err := mmde.EnumAudioEndpoints(wca.ERender, wca.DEVICE_STATE_ACTIVE, &dc); err != nil {
		return nil, fmt.Errorf("wasapi: EnumAudioEndpoints: %w", err)
	}
	defer dc.Release()

	var count uint32
	if err := dc.GetCount(&count); err != nil {
		return nil, fmt.Errorf("wasapi: IMMDeviceCollection.GetCount: %w", err)
	}

	devices := make([]DeviceInfo, 0, count)
	for i := uint32(0); i < count; i++ {
		var mmd *wca.IMMDevice
		if err := dc.Item(i, &mmd); err != nil || mmd == nil {
			continue
		}
		var id string
		_ = mmd.GetId(&id)

		name := readDeviceFriendlyName(mmd)
		if name == "" {
			name = id
		}
		mmd.Release()

		devices = append(devices, DeviceInfo{
			ID:           id,
			Name:         name,
			IsDefault:    id != "" && id == defaultID,
			IsVirtualMic: IsVirtualMicName(name),
			IsLoopback:   true,
		})
	}
	return devices, nil
}

func readDeviceFriendlyName(mmd *wca.IMMDevice) string {
	var ps *wca.IPropertyStore
	if err := mmd.OpenPropertyStore(wca.STGM_READ, &ps); err != nil || ps == nil {
		return ""
	}
	defer ps.Release()

	var pv wca.PROPVARIANT
	if err := ps.GetValue(&wca.PKEY_Device_FriendlyName, &pv); err != nil {
		return ""
	}
	return pv.String()
}

// findRenderDeviceCOM locates an active render IMMDevice by ID, or returns the default
// console render endpoint when deviceID is empty. If preferVirtualMic is true and deviceID
// is empty, it selects the first active virtual microphone render endpoint.
func findRenderDeviceCOM(mmde *wca.IMMDeviceEnumerator, deviceID string, preferVirtualMic bool) (*wca.IMMDevice, error) {
	if deviceID == "" && !preferVirtualMic {
		var mmd *wca.IMMDevice
		if err := mmde.GetDefaultAudioEndpoint(wca.ERender, wca.EConsole, &mmd); err != nil {
			return nil, fmt.Errorf("wasapi: GetDefaultAudioEndpoint: %w", err)
		}
		return mmd, nil
	}

	var dc *wca.IMMDeviceCollection
	if err := mmde.EnumAudioEndpoints(wca.ERender, wca.DEVICE_STATE_ACTIVE, &dc); err != nil {
		return nil, fmt.Errorf("wasapi: EnumAudioEndpoints: %w", err)
	}
	defer dc.Release()

	var count uint32
	if err := dc.GetCount(&count); err != nil {
		return nil, fmt.Errorf("wasapi: GetCount: %w", err)
	}

	for i := uint32(0); i < count; i++ {
		var mmd *wca.IMMDevice
		if err := dc.Item(i, &mmd); err != nil || mmd == nil {
			continue
		}
		var id string
		_ = mmd.GetId(&id)
		name := readDeviceFriendlyName(mmd)

		if deviceID != "" && id == deviceID {
			return mmd, nil
		}
		if deviceID == "" && preferVirtualMic && IsVirtualMicName(name) {
			return mmd, nil
		}
		mmd.Release()
	}

	if preferVirtualMic && deviceID == "" {
		return nil, errors.New("wasapi: no virtual microphone render endpoint found (install Steam Streaming Microphone or VB-CABLE)")
	}
	return nil, fmt.Errorf("wasapi: render device %q not found", deviceID)
}

// StartLoopback opens the selected render endpoint (or system default when deviceID is empty)
// in WASAPI shared loopback mode, captures audio, resamples to 48 kHz stereo PCM16LE,
// and emits exact 5 ms (240 frames = 960 bytes) chunks to onPCM16.
func (e *WASAPIEngine) StartLoopback(deviceID string, onPCM16 func([]byte)) error {
	e.stopLoopback()

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	initErrCh := make(chan error, 1)

	e.mu.Lock()
	e.loopbackStop = stopCh
	e.loopbackDone = doneCh
	e.mu.Unlock()

	go e.runLoopbackLoop(deviceID, onPCM16, stopCh, doneCh, initErrCh)

	if err := <-initErrCh; err != nil {
		e.stopLoopback()
		return err
	}
	return nil
}

func (e *WASAPIEngine) stopLoopback() {
	e.mu.Lock()
	stopCh := e.loopbackStop
	doneCh := e.loopbackDone
	e.loopbackStop = nil
	e.loopbackDone = nil
	e.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	if doneCh != nil {
		<-doneCh
	}
	e.downlinkRMS.Store(math.Float64bits(0))
}

func (e *WASAPIEngine) runLoopbackLoop(
	deviceID string,
	onPCM16 func([]byte),
	stopCh <-chan struct{},
	doneCh chan<- struct{},
	initErrCh chan<- error,
) {
	defer close(doneCh)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	cleanup, err := initCOM()
	if err != nil {
		initErrCh <- err
		return
	}
	defer cleanup()

	var mmde *wca.IMMDeviceEnumerator
	if err := wca.CoCreateInstance(
		wca.CLSID_MMDeviceEnumerator,
		0,
		wca.CLSCTX_ALL,
		wca.IID_IMMDeviceEnumerator,
		&mmde,
	); err != nil {
		initErrCh <- fmt.Errorf("wasapi loopback: CoCreateInstance: %w", err)
		return
	}
	defer mmde.Release()

	mmd, err := findRenderDeviceCOM(mmde, deviceID, false)
	if err != nil {
		initErrCh <- fmt.Errorf("wasapi loopback: %w", err)
		return
	}
	defer mmd.Release()

	var ac *wca.IAudioClient
	if err := mmd.Activate(wca.IID_IAudioClient, wca.CLSCTX_ALL, nil, &ac); err != nil {
		initErrCh <- fmt.Errorf("wasapi loopback: Activate(IAudioClient): %w", err)
		return
	}
	defer ac.Release()

	var wfx *wca.WAVEFORMATEX
	if err := ac.GetMixFormat(&wfx); err != nil {
		initErrCh <- fmt.Errorf("wasapi loopback: GetMixFormat: %w", err)
		return
	}
	defer ole.CoTaskMemFree(uintptr(unsafe.Pointer(wfx)))

	var defaultPeriod, minPeriod wca.REFERENCE_TIME
	_ = ac.GetDevicePeriod(&defaultPeriod, &minPeriod)
	bufDur := wca.REFERENCE_TIME(200000) // 20 ms in 100 ns units
	if defaultPeriod > bufDur {
		bufDur = defaultPeriod
	}

	if err := ac.Initialize(
		wca.AUDCLNT_SHAREMODE_SHARED,
		wca.AUDCLNT_STREAMFLAGS_LOOPBACK,
		bufDur,
		0,
		wfx,
		nil,
	); err != nil {
		initErrCh <- fmt.Errorf("wasapi loopback: Initialize: %w", err)
		return
	}

	var acc *wca.IAudioCaptureClient
	if err := ac.GetService(wca.IID_IAudioCaptureClient, &acc); err != nil {
		initErrCh <- fmt.Errorf("wasapi loopback: GetService(IAudioCaptureClient): %w", err)
		return
	}
	defer acc.Release()

	if err := ac.Start(); err != nil {
		initErrCh <- fmt.Errorf("wasapi loopback: Start: %w", err)
		return
	}
	defer ac.Stop()

	srcChannels := int(wfx.NChannels)
	srcRate := int(wfx.NSamplesPerSec)
	bitsPerSample := int(wfx.WBitsPerSample)
	blockAlign := int(wfx.NBlockAlign)
	if srcChannels <= 0 {
		srcChannels = 2
	}
	if srcRate <= 0 {
		srcRate = TargetSampleRate
	}
	if blockAlign <= 0 {
		blockAlign = srcChannels * (bitsPerSample / 8)
	}

	resampler := NewLinearResampler(LoopbackChannels, srcRate, TargetSampleRate)
	accum := make([]float32, 0, FrameSamplesPerChannel*LoopbackChannels*4)
	const chunkSamples = FrameSamplesPerChannel * LoopbackChannels // 480 samples = 960 bytes

	initErrCh <- nil

	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()

	idleTicks := 0
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			hadPacket := false
			for {
				var nextFrames uint32
				if err := acc.GetNextPacketSize(&nextFrames); err != nil || nextFrames == 0 {
					break
				}
				var data *byte
				var availFrames uint32
				var flags uint32
				var devPos, qpcPos uint64
				if err := acc.GetBuffer(&data, &availFrames, &flags, &devPos, &qpcPos); err != nil {
					break
				}
				hadPacket = true

				var f32 []float32
				if availFrames > 0 {
					if (flags&wca.AUDCLNT_BUFFERFLAGS_SILENT) != 0 || e.spkMuted.Load() || data == nil {
						f32 = make([]float32, int(availFrames)*srcChannels)
					} else {
						rawBytes := unsafe.Slice(data, int(availFrames)*blockAlign)
						f32 = decodeWASAPIToF32(rawBytes, int(availFrames), srcChannels, bitsPerSample)
					}
				}
				_ = acc.ReleaseBuffer(availFrames)

				if len(f32) == 0 {
					continue
				}

				stereo := AdaptChannelsF32(f32, srcChannels, LoopbackChannels)
				resampled := resampler.Process(stereo)
				if len(resampled) == 0 {
					continue
				}

				e.downlinkRMS.Store(math.Float64bits(ComputeRMSF32(resampled)))
				accum = append(accum, resampled...)

				for len(accum) >= chunkSamples {
					chunkPCM := F32ToPCM16(accum[:chunkSamples])
					if onPCM16 != nil && !e.spkMuted.Load() {
						onPCM16(chunkPCM)
					}
					remaining := len(accum) - chunkSamples
					copy(accum[:remaining], accum[chunkSamples:])
					accum = accum[:remaining]
				}
			}

			if !hadPacket {
				idleTicks++
				if idleTicks > 25 {
					e.downlinkRMS.Store(math.Float64bits(0))
				}
			} else {
				idleTicks = 0
			}
		}
	}
}

// StartVirtualMicOutput opens the selected virtual microphone render endpoint (e.g.
// Steam Streaming Microphone or CABLE Input) in WASAPI shared mode and continuously
// renders uplink PCM fed through WriteUplinkPCM.
func (e *WASAPIEngine) StartVirtualMicOutput(deviceID string) error {
	e.stopVirtualMic()

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	initErrCh := make(chan error, 1)

	e.mu.Lock()
	e.renderStop = stopCh
	e.renderDone = doneCh
	e.mu.Unlock()

	go e.runVirtualMicLoop(deviceID, stopCh, doneCh, initErrCh)

	if err := <-initErrCh; err != nil {
		e.stopVirtualMic()
		return err
	}
	return nil
}

func (e *WASAPIEngine) stopVirtualMic() {
	e.mu.Lock()
	stopCh := e.renderStop
	doneCh := e.renderDone
	e.renderStop = nil
	e.renderDone = nil
	e.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	if doneCh != nil {
		<-doneCh
	}
	e.uplinkRing.Clear()
	e.uplinkRMS.Store(math.Float64bits(0))
}

func (e *WASAPIEngine) runVirtualMicLoop(
	deviceID string,
	stopCh <-chan struct{},
	doneCh chan<- struct{},
	initErrCh chan<- error,
) {
	defer close(doneCh)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	cleanup, err := initCOM()
	if err != nil {
		initErrCh <- err
		return
	}
	defer cleanup()

	var mmde *wca.IMMDeviceEnumerator
	if err := wca.CoCreateInstance(
		wca.CLSID_MMDeviceEnumerator,
		0,
		wca.CLSCTX_ALL,
		wca.IID_IMMDeviceEnumerator,
		&mmde,
	); err != nil {
		initErrCh <- fmt.Errorf("wasapi render: CoCreateInstance: %w", err)
		return
	}
	defer mmde.Release()

	mmd, err := findRenderDeviceCOM(mmde, deviceID, true)
	if err != nil {
		initErrCh <- fmt.Errorf("wasapi render: %w", err)
		return
	}
	defer mmd.Release()

	var ac *wca.IAudioClient
	if err := mmd.Activate(wca.IID_IAudioClient, wca.CLSCTX_ALL, nil, &ac); err != nil {
		initErrCh <- fmt.Errorf("wasapi render: Activate(IAudioClient): %w", err)
		return
	}
	defer ac.Release()

	var wfx *wca.WAVEFORMATEX
	if err := ac.GetMixFormat(&wfx); err != nil {
		initErrCh <- fmt.Errorf("wasapi render: GetMixFormat: %w", err)
		return
	}
	defer ole.CoTaskMemFree(uintptr(unsafe.Pointer(wfx)))

	var defaultPeriod, minPeriod wca.REFERENCE_TIME
	_ = ac.GetDevicePeriod(&defaultPeriod, &minPeriod)
	bufDur := wca.REFERENCE_TIME(300000) // 30 ms shared buffer
	if defaultPeriod > bufDur {
		bufDur = defaultPeriod
	}

	if err := ac.Initialize(
		wca.AUDCLNT_SHAREMODE_SHARED,
		0,
		bufDur,
		0,
		wfx,
		nil,
	); err != nil {
		initErrCh <- fmt.Errorf("wasapi render: Initialize: %w", err)
		return
	}

	var bufFrames uint32
	if err := ac.GetBufferSize(&bufFrames); err != nil {
		initErrCh <- fmt.Errorf("wasapi render: GetBufferSize: %w", err)
		return
	}

	var arc *wca.IAudioRenderClient
	if err := ac.GetService(wca.IID_IAudioRenderClient, &arc); err != nil {
		initErrCh <- fmt.Errorf("wasapi render: GetService(IAudioRenderClient): %w", err)
		return
	}
	defer arc.Release()

	if err := ac.Start(); err != nil {
		initErrCh <- fmt.Errorf("wasapi render: Start: %w", err)
		return
	}
	defer ac.Stop()

	dstChannels := int(wfx.NChannels)
	dstRate := int(wfx.NSamplesPerSec)
	bitsPerSample := int(wfx.WBitsPerSample)
	blockAlign := int(wfx.NBlockAlign)
	if dstChannels <= 0 {
		dstChannels = 2
	}
	if dstRate <= 0 {
		dstRate = TargetSampleRate
	}
	if blockAlign <= 0 {
		blockAlign = dstChannels * (bitsPerSample / 8)
	}

	// Keep render queue latency tight (~10 ms target padding).
	targetPadding := uint32(dstRate / 100)
	if targetPadding < 64 {
		targetPadding = 64
	}
	if targetPadding > bufFrames {
		targetPadding = bufFrames
	}

	resampler := NewLinearResampler(2, TargetSampleRate, dstRate)
	resampledQueue := make([]float32, 0, dstRate/20*2)
	ringScratch := make([]float32, FrameSamplesPerChannel*2*2)

	initErrCh <- nil

	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			var padding uint32
			if err := ac.GetCurrentPadding(&padding); err != nil {
				continue
			}
			if padding >= targetPadding {
				continue
			}
			needFrames := targetPadding - padding
			avail := bufFrames - padding
			if needFrames > avail {
				needFrames = avail
			}
			if needFrames == 0 {
				continue
			}

			// Pull enough 48 kHz stereo samples from uplinkRing and resample to dstRate.
			needStereoSamples := int(needFrames) * 2
			for len(resampledQueue) < needStereoSamples {
				n := e.uplinkRing.Read(ringScratch)
				if n == 0 {
					break
				}
				// Ensure even stereo sample count.
				n &^= 1
				if n == 0 {
					break
				}
				if dstRate == TargetSampleRate {
					resampledQueue = append(resampledQueue, ringScratch[:n]...)
				} else {
					rs := resampler.Process(ringScratch[:n])
					resampledQueue = append(resampledQueue, rs...)
				}
			}

			stereoOut := make([]float32, needStereoSamples)
			if len(resampledQueue) > 0 {
				take := needStereoSamples
				if len(resampledQueue) < take {
					take = len(resampledQueue)
				}
				copy(stereoOut[:take], resampledQueue[:take])
				rem := len(resampledQueue) - take
				copy(resampledQueue[:rem], resampledQueue[take:])
				resampledQueue = resampledQueue[:rem]
			}

			adapted := AdaptChannelsF32(stereoOut, 2, dstChannels)

			var data *byte
			if err := arc.GetBuffer(needFrames, &data); err != nil || data == nil {
				continue
			}
			dstBytes := unsafe.Slice(data, int(needFrames)*blockAlign)
			encodeF32ToWASAPI(adapted, dstBytes, bitsPerSample)
			_ = arc.ReleaseBuffer(needFrames, 0)
		}
	}
}

// WriteUplinkPCM pushes mobile microphone PCM16LE (48 kHz, mono or stereo) into the
// virtual microphone ring buffer after applying gain, soft-knee peak limiting, and stereo upmix.
func (e *WASAPIEngine) WriteUplinkPCM(pcm16 []byte, channels int) {
	if len(pcm16) == 0 || e.micMuted.Load() {
		e.uplinkRMS.Store(math.Float64bits(0))
		return
	}
	if channels != 1 && channels != 2 {
		channels = 1
	}

	samples := PCM16ToF32(pcm16)
	gainDB := math.Float64frombits(e.micGainBits.Load())
	ApplyGainAndLimitF32(samples, gainDB)
	e.uplinkRMS.Store(math.Float64bits(ComputeRMSF32(samples)))

	if channels == 1 {
		samples = MonoToStereoF32(samples)
	}
	e.uplinkRing.Write(samples)
}

func (e *WASAPIEngine) SetMicGainDB(db float64) {
	e.micGainBits.Store(math.Float64bits(db))
}

func (e *WASAPIEngine) SetMicMuted(muted bool) {
	e.micMuted.Store(muted)
	if muted {
		e.uplinkRing.Clear()
		e.uplinkRMS.Store(math.Float64bits(0))
	}
}

func (e *WASAPIEngine) SetSpeakerMuted(muted bool) {
	e.spkMuted.Store(muted)
	if muted {
		e.downlinkRMS.Store(math.Float64bits(0))
	}
}

func (e *WASAPIEngine) UplinkRMS() float64 {
	return math.Float64frombits(e.uplinkRMS.Load())
}

func (e *WASAPIEngine) DownlinkRMS() float64 {
	return math.Float64frombits(e.downlinkRMS.Load())
}

func (e *WASAPIEngine) Close() error {
	e.stopLoopback()
	e.stopVirtualMic()
	return nil
}

func decodeWASAPIToF32(raw []byte, frames, channels, bitsPerSample int) []float32 {
	totalSamples := frames * channels
	out := make([]float32, totalSamples)
	switch bitsPerSample {
	case 32:
		if len(raw) < totalSamples*4 {
			totalSamples = len(raw) / 4
		}
		for i := 0; i < totalSamples; i++ {
			bits := binary.LittleEndian.Uint32(raw[i*4 : i*4+4])
			out[i] = math.Float32frombits(bits)
		}
	case 16:
		if len(raw) < totalSamples*2 {
			totalSamples = len(raw) / 2
		}
		for i := 0; i < totalSamples; i++ {
			s := int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
			out[i] = float32(s) / 32768.0
		}
	}
	return out
}

func encodeF32ToWASAPI(samples []float32, dst []byte, bitsPerSample int) {
	switch bitsPerSample {
	case 32:
		n := len(samples)
		if maxN := len(dst) / 4; maxN < n {
			n = maxN
		}
		for i := 0; i < n; i++ {
			binary.LittleEndian.PutUint32(dst[i*4:i*4+4], math.Float32bits(samples[i]))
		}
	case 16:
		F32ToPCM16Into(samples, dst)
	default:
		for i := range dst {
			dst[i] = 0
		}
	}
}

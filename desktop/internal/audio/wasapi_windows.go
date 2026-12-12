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
	"syscall"
	"time"
	"unsafe"

	"github.com/go-ole/go-ole"
	"github.com/moutend/go-wca/pkg/wca"
)

const (
	// 40 ms stereo @ 48 kHz = 1920 stereo frames = 3840 float32 samples.
	uplinkRingCapacitySamples = (TargetSampleRate * 40 / 1000) * 2

	waveFormatPCM        = 0x0001
	waveFormatIEEEFloat  = 0x0003
	waveFormatExtensible = 0xFFFE

	// Windows COM HRESULTs for fatal WASAPI stream conditions.
	hresultAudclntNotInitialized    = 0x88890001
	hresultAudclntDeviceInvalidated = 0x88890004
	hresultAudclntServiceNotRunning = 0x88890010

	// VT_LPWSTR constant for PROPVARIANT fallback cleanup.
	vtLPWSTR = 31

	// Exit stream loops after this many consecutive COM errors.
	maxConsecutiveCOMErrors = 50

	// Win32 WaitForMultipleObjects return codes and safety timeout.
	winWaitObject0     = 0x00000000
	winWaitTimeout     = 0x00000102
	winWaitFailed      = 0xFFFFFFFF
	eventWaitTimeoutMS = 50
)

var (
	ole32DLL                   = syscall.NewLazyDLL("ole32.dll")
	procPropVariantClear       = ole32DLL.NewProc("PropVariantClear")
	kernel32DLL                = syscall.NewLazyDLL("kernel32.dll")
	procCreateEventW           = kernel32DLL.NewProc("CreateEventW")
	procSetEvent               = kernel32DLL.NewProc("SetEvent")
	procWaitForMultipleObjects = kernel32DLL.NewProc("WaitForMultipleObjects")

	ksSubformatPCM = ole.GUID{
		Data1: 0x00000001,
		Data2: 0x0000,
		Data3: 0x0010,
		Data4: [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71},
	}
	ksSubformatIEEEFloat = ole.GUID{
		Data1: 0x00000003,
		Data2: 0x0000,
		Data3: 0x0010,
		Data4: [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71},
	}
)

func createWin32Event(manualReset bool) (uintptr, error) {
	var mr uintptr
	if manualReset {
		mr = 1
	}
	h, _, err := procCreateEventW.Call(0, mr, 0, 0)
	if h == 0 {
		return 0, fmt.Errorf("CreateEventW failed: %w", err)
	}
	return h, nil
}

func setWin32Event(h uintptr) {
	if h != 0 {
		_, _, _ = procSetEvent.Call(h)
	}
}

func closeWin32Handle(h uintptr) {
	if h != 0 {
		_ = syscall.CloseHandle(syscall.Handle(h))
	}
}

func waitForAudioOrStop(audioEvent, stopEvent uintptr, timeoutMS uint32) uint32 {
	handles := [2]uintptr{audioEvent, stopEvent}
	r, _, _ := procWaitForMultipleObjects.Call(
		2,
		uintptr(unsafe.Pointer(&handles[0])),
		0, // bWaitAll = FALSE
		uintptr(timeoutMS),
	)
	return uint32(r)
}

func fallbackTickerDuration(defaultPeriod wca.REFERENCE_TIME) time.Duration {
	if defaultPeriod > 0 {
		// Poll at half the device period, clamped to [5 ms, 10 ms].
		half := time.Duration(defaultPeriod) * 100 * time.Nanosecond / 2
		if half < 5*time.Millisecond {
			return 5 * time.Millisecond
		}
		if half > 10*time.Millisecond {
			return 10 * time.Millisecond
		}
		return half
	}
	return 5 * time.Millisecond
}

// WASAPIEngine implements AudioEngine using pure-Go Windows Core Audio (WASAPI)
// via github.com/moutend/go-wca and github.com/go-ole/go-ole (zero CGO).
type WASAPIEngine struct {
	// lifeMu serializes StartLoopback, StopLoopback, StartVirtualMicOutput,
	// StopVirtualMicOutput, and Close so concurrent lifecycle calls cannot
	// race or orphan COM audio threads.
	lifeMu sync.Mutex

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

func isFatalWASAPIError(err error) bool {
	if err == nil {
		return false
	}
	var oleErr *ole.OleError
	if !errors.As(err, &oleErr) {
		return false
	}
	switch oleErr.Code() {
	case hresultAudclntDeviceInvalidated, hresultAudclntServiceNotRunning, hresultAudclntNotInitialized:
		return true
	default:
		return false
	}
}

// propVariantClear releases any CoTaskMem-allocated data inside a PROPVARIANT
// (such as VT_LPWSTR returned by IPropertyStore.GetValue).
func propVariantClear(pv *wca.PROPVARIANT) {
	if pv == nil {
		return
	}
	if procPropVariantClear.Find() == nil {
		r1, _, _ := procPropVariantClear.Call(uintptr(unsafe.Pointer(pv)))
		if r1 == 0 {
			return
		}
	}
	if pv.VT == vtLPWSTR && pv.Val != 0 {
		ole.CoTaskMemFree(uintptr(pv.Val))
		pv.Val = 0
		pv.VT = ole.VT_EMPTY
	}
}

// detectSampleFormat inspects wfx.WFormatTag, wfx.WBitsPerSample, and (for
// WAVE_FORMAT_EXTENSIBLE) the packed SubFormat GUID at byte offset 24..40.
func detectSampleFormat(wfx *wca.WAVEFORMATEX) (SampleFormat, error) {
	if wfx == nil {
		return SampleFormatUnknown, errors.New("wasapi: nil WAVEFORMATEX")
	}
	bits := int(wfx.WBitsPerSample)

	switch wfx.WFormatTag {
	case waveFormatIEEEFloat:
		if bits == 32 {
			return SampleFormatF32, nil
		}
		return SampleFormatUnknown, fmt.Errorf("wasapi: unsupported IEEE float bit depth %d", bits)

	case waveFormatPCM:
		switch bits {
		case 16:
			return SampleFormatI16, nil
		case 24:
			return SampleFormatI24, nil
		case 32:
			return SampleFormatI32, nil
		default:
			return SampleFormatUnknown, fmt.Errorf("wasapi: unsupported PCM bit depth %d", bits)
		}

	case waveFormatExtensible:
		if wfx.CbSize < 22 {
			return SampleFormatUnknown, fmt.Errorf("wasapi: WAVE_FORMAT_EXTENSIBLE cbSize=%d < 22", wfx.CbSize)
		}
		// Read raw packed C struct bytes directly to avoid Go's 2-byte alignment
		// padding at the end of wca.WAVEFORMATEX (18 bytes packed vs 20 bytes in Go).
		raw := unsafe.Slice((*byte)(unsafe.Pointer(wfx)), 40)
		var sub ole.GUID
		sub.Data1 = binary.LittleEndian.Uint32(raw[24:28])
		sub.Data2 = binary.LittleEndian.Uint16(raw[28:30])
		sub.Data3 = binary.LittleEndian.Uint16(raw[30:32])
		copy(sub.Data4[:], raw[32:40])

		switch sub {
		case ksSubformatIEEEFloat:
			if bits == 32 {
				return SampleFormatF32, nil
			}
			return SampleFormatUnknown, fmt.Errorf("wasapi: unsupported extensible IEEE float bit depth %d", bits)
		case ksSubformatPCM:
			switch bits {
			case 16:
				return SampleFormatI16, nil
			case 24:
				return SampleFormatI24, nil
			case 32:
				return SampleFormatI32, nil
			default:
				return SampleFormatUnknown, fmt.Errorf("wasapi: unsupported extensible PCM bit depth %d", bits)
			}
		default:
			return SampleFormatUnknown, fmt.Errorf("wasapi: unsupported extensible subformat %s (%d-bit)", sub.String(), bits)
		}

	default:
		return SampleFormatUnknown, fmt.Errorf("wasapi: unsupported wave format tag 0x%04x (%d-bit)", wfx.WFormatTag, bits)
	}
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
	// Note: go-wca PROPVARIANT.String() already calls ole.CoTaskMemFree(uintptr(v)).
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
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()

	e.stopLoopbackLocked()

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	initErrCh := make(chan error, 1)

	e.mu.Lock()
	e.loopbackStop = stopCh
	e.loopbackDone = doneCh
	e.mu.Unlock()

	go e.runLoopbackLoop(deviceID, onPCM16, stopCh, doneCh, initErrCh)

	if err := <-initErrCh; err != nil {
		e.stopLoopbackLocked()
		return err
	}
	return nil
}

// StopLoopback stops the active WASAPI loopback capture stream and releases its COM thread.
func (e *WASAPIEngine) StopLoopback() {
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	e.stopLoopbackLocked()
}

func (e *WASAPIEngine) stopLoopbackLocked() {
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
	defer e.downlinkRMS.Store(math.Float64bits(0))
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
	defer func() {
		if ac != nil {
			ac.Release()
		}
	}()

	var wfx *wca.WAVEFORMATEX
	if err := ac.GetMixFormat(&wfx); err != nil {
		initErrCh <- fmt.Errorf("wasapi loopback: GetMixFormat: %w", err)
		return
	}
	defer ole.CoTaskMemFree(uintptr(unsafe.Pointer(wfx)))

	sampleFmt, err := detectSampleFormat(wfx)
	if err != nil {
		initErrCh <- fmt.Errorf("wasapi loopback: %w", err)
		return
	}

	var defaultPeriod, minPeriod wca.REFERENCE_TIME
	_ = ac.GetDevicePeriod(&defaultPeriod, &minPeriod)
	bufDur := wca.REFERENCE_TIME(200000) // 20 ms in 100 ns units
	if defaultPeriod > bufDur {
		bufDur = defaultPeriod
	}

	// Prefer event-driven loopback (zero busy-polling); fall back to device-period
	// ticker only if the audio driver rejects AUDCLNT_STREAMFLAGS_EVENTCALLBACK.
	eventDriven := false
	var audioEvent uintptr
	var stopEvent uintptr

	if err := ac.Initialize(
		wca.AUDCLNT_SHAREMODE_SHARED,
		wca.AUDCLNT_STREAMFLAGS_LOOPBACK|wca.AUDCLNT_STREAMFLAGS_EVENTCALLBACK,
		bufDur,
		0,
		wfx,
		nil,
	); err == nil {
		ev, evErr := createWin32Event(false)
		if evErr != nil {
			initErrCh <- fmt.Errorf("wasapi loopback: %w", evErr)
			return
		}
		audioEvent = ev
		defer closeWin32Handle(audioEvent)

		sev, sevErr := createWin32Event(true)
		if sevErr != nil {
			initErrCh <- fmt.Errorf("wasapi loopback: %w", sevErr)
			return
		}
		stopEvent = sev
		defer closeWin32Handle(stopEvent)

		if setErr := ac.SetEventHandle(audioEvent); setErr != nil {
			initErrCh <- fmt.Errorf("wasapi loopback: SetEventHandle: %w", setErr)
			return
		}
		eventDriven = true
	} else {
		// Re-activate IAudioClient cleanly before non-event Initialize fallback.
		ac.Release()
		ac = nil
		if actErr := mmd.Activate(wca.IID_IAudioClient, wca.CLSCTX_ALL, nil, &ac); actErr != nil {
			initErrCh <- fmt.Errorf("wasapi loopback: Activate(IAudioClient) fallback: %w", actErr)
			return
		}
		if fbErr := ac.Initialize(
			wca.AUDCLNT_SHAREMODE_SHARED,
			wca.AUDCLNT_STREAMFLAGS_LOOPBACK,
			bufDur,
			0,
			wfx,
			nil,
		); fbErr != nil {
			initErrCh <- fmt.Errorf("wasapi loopback: Initialize: %w", fbErr)
			return
		}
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

	if eventDriven {
		// Signal stopEvent when stopCh closes; registered after closeWin32Handle(stopEvent)
		// so LIFO defers guarantee this watcher exits before stopEvent is closed.
		watchDone := make(chan struct{})
		watchExit := make(chan struct{})
		go func() {
			defer close(watchExit)
			select {
			case <-stopCh:
				setWin32Event(stopEvent)
			case <-watchDone:
			}
		}()
		defer func() {
			close(watchDone)
			<-watchExit
		}()
	}

	srcChannels := int(wfx.NChannels)
	srcRate := int(wfx.NSamplesPerSec)
	blockAlign := int(wfx.NBlockAlign)
	if srcChannels <= 0 {
		srcChannels = 2
	}
	if srcRate <= 0 {
		srcRate = TargetSampleRate
	}
	if blockAlign <= 0 {
		blockAlign = srcChannels * sampleFmt.BytesPerSample()
	}

	resampler := NewLinearResampler(LoopbackChannels, srcRate, TargetSampleRate)
	const chunkSamples = FrameSamplesPerChannel * LoopbackChannels // 480 samples = 960 bytes
	accum := make([]float32, 0, chunkSamples*4)
	f32Scratch := make([]float32, 0, 1024*srcChannels)
	stereoScratch := make([]float32, 0, 1024*LoopbackChannels)
	resampledScratch := make([]float32, 0, 1024*LoopbackChannels)
	pcmScratch := make([]byte, LoopbackFrameBytes)

	initErrCh <- nil

	lastPacketTime := time.Now()
	consecErrs := 0

	drainPackets := func() bool {
		hadPacket := false
		for {
			var nextFrames uint32
			if err := acc.GetNextPacketSize(&nextFrames); err != nil {
				consecErrs++
				if isFatalWASAPIError(err) || consecErrs >= maxConsecutiveCOMErrors {
					return false
				}
				break
			}
			// Do not reset consecErrs on probe-only GetNextPacketSize; only reset
			// once GetBuffer + ReleaseBuffer succeed.
			if nextFrames == 0 {
				break
			}

			var data *byte
			var availFrames uint32
			var flags uint32
			var devPos, qpcPos uint64
			if err := acc.GetBuffer(&data, &availFrames, &flags, &devPos, &qpcPos); err != nil {
				consecErrs++
				if isFatalWASAPIError(err) || consecErrs >= maxConsecutiveCOMErrors {
					return false
				}
				break
			}

			nSamples := int(availFrames) * srcChannels
			if nSamples > 0 {
				if cap(f32Scratch) < nSamples {
					f32Scratch = make([]float32, nSamples)
				} else {
					f32Scratch = f32Scratch[:nSamples]
				}
				if (flags&wca.AUDCLNT_BUFFERFLAGS_SILENT) != 0 || e.spkMuted.Load() || data == nil {
					clear(f32Scratch)
				} else {
					rawBytes := unsafe.Slice(data, int(availFrames)*blockAlign)
					decoded := DecodeSamplesToF32Into(rawBytes, int(availFrames), srcChannels, sampleFmt, f32Scratch)
					f32Scratch = f32Scratch[:decoded]
				}
			} else {
				f32Scratch = f32Scratch[:0]
			}

			if err := acc.ReleaseBuffer(availFrames); err != nil {
				consecErrs++
				if isFatalWASAPIError(err) || consecErrs >= maxConsecutiveCOMErrors {
					return false
				}
				break
			}
			consecErrs = 0
			hadPacket = true
			lastPacketTime = time.Now()

			if len(f32Scratch) == 0 {
				continue
			}

			stereoScratch = AdaptChannelsF32Into(f32Scratch, srcChannels, LoopbackChannels, stereoScratch)
			resampledScratch = resampler.ProcessInto(stereoScratch, resampledScratch)
			if len(resampledScratch) == 0 {
				continue
			}

			e.downlinkRMS.Store(math.Float64bits(ComputeRMSF32(resampledScratch)))
			accum = append(accum, resampledScratch...)

			for len(accum) >= chunkSamples {
				F32ToPCM16Into(accum[:chunkSamples], pcmScratch)
				if onPCM16 != nil && !e.spkMuted.Load() {
					onPCM16(pcmScratch)
				}
				remaining := len(accum) - chunkSamples
				copy(accum[:remaining], accum[chunkSamples:])
				accum = accum[:remaining]
			}
		}

		if !hadPacket && time.Since(lastPacketTime) >= 50*time.Millisecond {
			e.downlinkRMS.Store(math.Float64bits(0))
		}
		return true
	}

	if eventDriven {
		for {
			select {
			case <-stopCh:
				return
			default:
			}

			waitRes := waitForAudioOrStop(audioEvent, stopEvent, eventWaitTimeoutMS)
			switch waitRes {
			case winWaitObject0 + 1:
				return
			case winWaitObject0, winWaitTimeout:
				if !drainPackets() {
					return
				}
			default:
				select {
				case <-stopCh:
					return
				default:
				}
				consecErrs++
				if consecErrs >= maxConsecutiveCOMErrors {
					return
				}
			}
		}
	}

	ticker := time.NewTicker(fallbackTickerDuration(defaultPeriod))
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			if !drainPackets() {
				return
			}
		}
	}
}

// StartVirtualMicOutput opens the selected virtual microphone render endpoint (e.g.
// Steam Streaming Microphone or CABLE Input) in WASAPI shared mode and continuously
// renders uplink PCM fed through WriteUplinkPCM.
func (e *WASAPIEngine) StartVirtualMicOutput(deviceID string) error {
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()

	e.stopVirtualMicLocked()

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	initErrCh := make(chan error, 1)

	e.mu.Lock()
	e.renderStop = stopCh
	e.renderDone = doneCh
	e.mu.Unlock()

	go e.runVirtualMicLoop(deviceID, stopCh, doneCh, initErrCh)

	if err := <-initErrCh; err != nil {
		e.stopVirtualMicLocked()
		return err
	}
	return nil
}

// StopVirtualMicOutput stops the active virtual microphone render stream and releases its COM thread.
func (e *WASAPIEngine) StopVirtualMicOutput() {
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	e.stopVirtualMicLocked()
}

func (e *WASAPIEngine) stopVirtualMicLocked() {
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
	defer e.uplinkRMS.Store(math.Float64bits(0))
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
	defer func() {
		if ac != nil {
			ac.Release()
		}
	}()

	var wfx *wca.WAVEFORMATEX
	if err := ac.GetMixFormat(&wfx); err != nil {
		initErrCh <- fmt.Errorf("wasapi render: GetMixFormat: %w", err)
		return
	}
	defer ole.CoTaskMemFree(uintptr(unsafe.Pointer(wfx)))

	sampleFmt, err := detectSampleFormat(wfx)
	if err != nil {
		initErrCh <- fmt.Errorf("wasapi render: %w", err)
		return
	}

	var defaultPeriod, minPeriod wca.REFERENCE_TIME
	_ = ac.GetDevicePeriod(&defaultPeriod, &minPeriod)
	bufDur := wca.REFERENCE_TIME(300000) // 30 ms shared buffer
	if defaultPeriod > bufDur {
		bufDur = defaultPeriod
	}

	// Prefer event-driven render (zero busy-polling); fall back to device-period
	// ticker only if the audio driver rejects AUDCLNT_STREAMFLAGS_EVENTCALLBACK.
	eventDriven := false
	var audioEvent uintptr
	var stopEvent uintptr

	if err := ac.Initialize(
		wca.AUDCLNT_SHAREMODE_SHARED,
		wca.AUDCLNT_STREAMFLAGS_EVENTCALLBACK,
		bufDur,
		0,
		wfx,
		nil,
	); err == nil {
		ev, evErr := createWin32Event(false)
		if evErr != nil {
			initErrCh <- fmt.Errorf("wasapi render: %w", evErr)
			return
		}
		audioEvent = ev
		defer closeWin32Handle(audioEvent)

		sev, sevErr := createWin32Event(true)
		if sevErr != nil {
			initErrCh <- fmt.Errorf("wasapi render: %w", sevErr)
			return
		}
		stopEvent = sev
		defer closeWin32Handle(stopEvent)

		if setErr := ac.SetEventHandle(audioEvent); setErr != nil {
			initErrCh <- fmt.Errorf("wasapi render: SetEventHandle: %w", setErr)
			return
		}
		eventDriven = true
	} else {
		// Re-activate IAudioClient cleanly before non-event Initialize fallback.
		ac.Release()
		ac = nil
		if actErr := mmd.Activate(wca.IID_IAudioClient, wca.CLSCTX_ALL, nil, &ac); actErr != nil {
			initErrCh <- fmt.Errorf("wasapi render: Activate(IAudioClient) fallback: %w", actErr)
			return
		}
		if fbErr := ac.Initialize(
			wca.AUDCLNT_SHAREMODE_SHARED,
			0,
			bufDur,
			0,
			wfx,
			nil,
		); fbErr != nil {
			initErrCh <- fmt.Errorf("wasapi render: Initialize: %w", fbErr)
			return
		}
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

	if eventDriven {
		// Signal stopEvent when stopCh closes; registered after closeWin32Handle(stopEvent)
		// so LIFO defers guarantee this watcher exits before stopEvent is closed.
		watchDone := make(chan struct{})
		watchExit := make(chan struct{})
		go func() {
			defer close(watchExit)
			select {
			case <-stopCh:
				setWin32Event(stopEvent)
			case <-watchDone:
			}
		}()
		defer func() {
			close(watchDone)
			<-watchExit
		}()
	}

	dstChannels := int(wfx.NChannels)
	dstRate := int(wfx.NSamplesPerSec)
	blockAlign := int(wfx.NBlockAlign)
	if dstChannels <= 0 {
		dstChannels = 2
	}
	if dstRate <= 0 {
		dstRate = TargetSampleRate
	}
	if blockAlign <= 0 {
		blockAlign = dstChannels * sampleFmt.BytesPerSample()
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
	rsScratch := make([]float32, 0, FrameSamplesPerChannel*2*3)
	stereoOut := make([]float32, 0, int(targetPadding)*2)
	adaptedScratch := make([]float32, 0, int(targetPadding)*dstChannels)

	initErrCh <- nil

	consecErrs := 0

	renderStep := func() bool {
		var padding uint32
		if err := ac.GetCurrentPadding(&padding); err != nil {
			consecErrs++
			if isFatalWASAPIError(err) || consecErrs >= maxConsecutiveCOMErrors {
				return false
			}
			return true
		}
		// Do not reset consecErrs on probe-only GetCurrentPadding; only reset
		// once GetBuffer + ReleaseBuffer succeed.
		if padding >= bufFrames || padding >= targetPadding {
			return true
		}
		needFrames := targetPadding - padding
		avail := bufFrames - padding
		if needFrames > avail {
			needFrames = avail
		}
		if needFrames == 0 {
			return true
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
				rsScratch = resampler.ProcessInto(ringScratch[:n], rsScratch)
				resampledQueue = append(resampledQueue, rsScratch...)
			}
		}

		if cap(stereoOut) < needStereoSamples {
			stereoOut = make([]float32, needStereoSamples)
		} else {
			stereoOut = stereoOut[:needStereoSamples]
		}

		take := 0
		if len(resampledQueue) > 0 {
			take = needStereoSamples
			if len(resampledQueue) < take {
				take = len(resampledQueue)
			}
			copy(stereoOut[:take], resampledQueue[:take])
			rem := len(resampledQueue) - take
			copy(resampledQueue[:rem], resampledQueue[take:])
			resampledQueue = resampledQueue[:rem]
		}
		if take < needStereoSamples {
			clear(stereoOut[take:])
		}

		adaptedScratch = AdaptChannelsF32Into(stereoOut, 2, dstChannels, adaptedScratch)

		var data *byte
		if err := arc.GetBuffer(needFrames, &data); err != nil {
			consecErrs++
			if isFatalWASAPIError(err) || consecErrs >= maxConsecutiveCOMErrors {
				return false
			}
			return true
		}
		if data == nil {
			return true
		}
		dstBytes := unsafe.Slice(data, int(needFrames)*blockAlign)
		EncodeF32ToSamples(adaptedScratch, dstBytes, sampleFmt)
		if err := arc.ReleaseBuffer(needFrames, 0); err != nil {
			consecErrs++
			if isFatalWASAPIError(err) || consecErrs >= maxConsecutiveCOMErrors {
				return false
			}
			return true
		}
		consecErrs = 0
		return true
	}

	if eventDriven {
		for {
			select {
			case <-stopCh:
				return
			default:
			}

			waitRes := waitForAudioOrStop(audioEvent, stopEvent, eventWaitTimeoutMS)
			switch waitRes {
			case winWaitObject0 + 1:
				return
			case winWaitObject0, winWaitTimeout:
				if !renderStep() {
					return
				}
			default:
				select {
				case <-stopCh:
					return
				default:
				}
				consecErrs++
				if consecErrs >= maxConsecutiveCOMErrors {
					return
				}
			}
		}
	}

	ticker := time.NewTicker(fallbackTickerDuration(defaultPeriod))
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			if !renderStep() {
				return
			}
		}
	}
}

// WriteUplinkPCM pushes mobile microphone PCM16LE (48 kHz, mono or stereo) into the
// virtual microphone ring buffer after optional gain/limiting and stereo upmix.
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
	if math.Abs(gainDB) >= 1e-6 {
		ApplyGainAndLimitF32(samples, gainDB)
	}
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
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	e.stopLoopbackLocked()
	e.stopVirtualMicLocked()
	return nil
}

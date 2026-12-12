package engine

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/acam-infra/voxrelay/desktop/internal/audio"
	"github.com/acam-infra/voxrelay/desktop/internal/protocol"
	"github.com/acam-infra/voxrelay/desktop/internal/transport"
)

const (
	minMicGainDB          = -12.0
	maxMicGainDB          = 18.0
	minSpeakerVolume      = 0.0
	maxSpeakerVolume      = 1.5
	downlinkQueueCapacity = 8
)

type downlinkFrame struct {
	pcm         []byte
	channels    uint8
	timestampUS uint64
}

type btStatusProvider interface {
	BluetoothListening() bool
}

func bluetoothListeningFrom(v any) bool {
	if v == nil {
		return false
	}
	if p, ok := v.(btStatusProvider); ok {
		return p.BluetoothListening()
	}
	return false
}

type downlinkSession struct {
	ch   chan downlinkFrame
	stop chan struct{}
	done chan struct{}
}

// enqueue pushes a downlink PCM frame without blocking. When the bounded queue
// is full (e.g. a stalled TCP client), it drops the oldest queued frame first.
func (d *downlinkSession) enqueue(frame downlinkFrame) {
	select {
	case d.ch <- frame:
		return
	default:
	}
	select {
	case <-d.ch:
	default:
	}
	select {
	case d.ch <- frame:
	default:
	}
}

// Config configures the VoxRelay desktop engine controller.
type Config struct {
	TCPPort            int
	UDPPort            int
	ServerName         string
	LoopbackDeviceID   string
	VirtualMicDeviceID string
	MicEnabled         bool
	SpeakerEnabled     bool
	MicGainDB          float64
	SpeakerVolume      float64
}

// DefaultConfig returns sensible VoxRelay desktop defaults.
func DefaultConfig() Config {
	return Config{
		TCPPort:        protocol.DefaultTCPPort,
		UDPPort:        protocol.DefaultUDPPort,
		MicEnabled:     true,
		SpeakerEnabled: true,
		MicGainDB:      0.0,
		SpeakerVolume:  1.0,
	}
}

// Snapshot is an immutable view of live server, USB, audio device, and telemetry state.
type Snapshot struct {
	Running              bool
	TCPPort              int
	UDPPort              int
	TCPAddr              string
	UDPAddr              string
	LocalIPs             []string
	WiFiDirectIPs        []string
	BluetoothReady       bool
	Connected            bool
	SessionID            uint32
	DeviceName           string
	ClientVersion        string
	TransportMode        string
	RemoteAddr           string
	ADBAvailable         bool
	USBConnected         bool
	USBDeviceSerial      string
	USBStatus            string
	Devices              []audio.DeviceInfo
	LoopbackDeviceID     string
	LoopbackDeviceName   string
	VirtualMicDeviceID   string
	VirtualMicDeviceName string
	MicEnabled           bool
	SpeakerEnabled       bool
	MicMuted             bool
	SpeakerMuted         bool
	MicGainDB            float64
	SpeakerVolume        float64
	UplinkRMS            float64
	DownlinkRMS          float64
	RTTMS                float64
	UplinkLossPct        float64
	DownlinkLossPct      float64
	JitterMS             float64
	LastError            string
}

// Controller orchestrates transport.Server, audio.AudioEngine, transport.ADBHelper,
// and live telemetry snapshots for both the VivaUI GUI and headless CLI.
type Controller struct {
	mu      sync.RWMutex
	cfg     Config
	engine  audio.AudioEngine
	adb     *transport.ADBHelper
	server  *transport.Server
	runCtx  context.Context
	cancel  context.CancelFunc
	rmsDone chan struct{}

	// Per-session decoupled downlink audio writer (capacity 8, drop-oldest).
	downlink         *downlinkSession
	downlinkSendHook func(pcm []byte, channels uint8, tsUS uint64) error

	// Local desktop privacy authority for microphone state.
	// Incoming remote control snapshots can never overwrite a locally disabled
	// or locally muted microphone on the desktop.
	localMicMuted     bool
	localMicDisabled  bool
	remoteMicMuted    bool
	remoteMicDisabled bool

	usbCleanup func() error

	onStateChange func(Snapshot)
	snap          Snapshot
}

func clampMicGainDB(db float64) float64 {
	if db < minMicGainDB {
		return minMicGainDB
	}
	if db > maxMicGainDB {
		return maxMicGainDB
	}
	return db
}

func clampSpeakerVolume(vol float64) float64 {
	if vol < minSpeakerVolume {
		return minSpeakerVolume
	}
	if vol > maxSpeakerVolume {
		return maxSpeakerVolume
	}
	return vol
}

// NewController constructs a new VoxRelay engine controller.
func NewController(cfg Config, eng audio.AudioEngine) *Controller {
	if cfg.TCPPort <= 0 {
		cfg.TCPPort = protocol.DefaultTCPPort
	}
	if cfg.UDPPort <= 0 {
		cfg.UDPPort = protocol.DefaultUDPPort
	}
	cfg.MicGainDB = clampMicGainDB(cfg.MicGainDB)
	if cfg.SpeakerVolume <= 0 {
		cfg.SpeakerVolume = 1.0
	}
	cfg.SpeakerVolume = clampSpeakerVolume(cfg.SpeakerVolume)
	if eng == nil {
		eng = audio.NewEngine()
	}

	adb := transport.NewADBHelper("")
	adbAvail := adb.Available()
	usbStatus := "ADB not found"
	if adbAvail {
		usbStatus = "Idle (click Setup USB Tunnel)"
	}

	lanIPs, wifiDirectIPs := discoverNetworkIPs()

	c := &Controller{
		cfg:              cfg,
		engine:           eng,
		adb:              adb,
		localMicDisabled: !cfg.MicEnabled,
		snap: Snapshot{
			TCPPort:        cfg.TCPPort,
			UDPPort:        cfg.UDPPort,
			LocalIPs:       lanIPs,
			WiFiDirectIPs:  wifiDirectIPs,
			ADBAvailable:   adbAvail,
			USBStatus:      usbStatus,
			MicEnabled:     cfg.MicEnabled,
			SpeakerEnabled: cfg.SpeakerEnabled,
			MicGainDB:      cfg.MicGainDB,
			SpeakerVolume:  cfg.SpeakerVolume,
		},
	}

	// Android owns mic gain and speaker volume DSP; desktop forwards raw PCM16LE.
	_, _ = c.RefreshDevices()
	return c
}

// SetOnStateChange registers a thread-safe callback invoked whenever state or telemetry updates.
func (c *Controller) SetOnStateChange(fn func(Snapshot)) {
	c.mu.Lock()
	c.onStateChange = fn
	c.mu.Unlock()
}

// Snapshot returns a copy of the current live telemetry and state snapshot.
func (c *Controller) Snapshot() Snapshot {
	c.mu.RLock()
	cp := c.cloneSnapshotLocked()
	c.mu.RUnlock()
	return cp
}

func (c *Controller) cloneSnapshotLocked() Snapshot {
	cp := c.snap
	if len(c.snap.LocalIPs) > 0 {
		cp.LocalIPs = append([]string(nil), c.snap.LocalIPs...)
	}
	if len(c.snap.WiFiDirectIPs) > 0 {
		cp.WiFiDirectIPs = append([]string(nil), c.snap.WiFiDirectIPs...)
	}
	if len(c.snap.Devices) > 0 {
		cp.Devices = append([]audio.DeviceInfo(nil), c.snap.Devices...)
	}
	return cp
}

func (c *Controller) emitState() {
	c.mu.RLock()
	fn := c.onStateChange
	if fn == nil {
		c.mu.RUnlock()
		return
	}
	snap := c.cloneSnapshotLocked()
	c.mu.RUnlock()
	fn(snap)
}

// RefreshDevices enumerates active render endpoints and auto-selects default loopback
// and virtual microphone devices if none are selected yet.
func (c *Controller) RefreshDevices() ([]audio.DeviceInfo, error) {
	devs, err := c.engine.ListRenderDevices()
	if err != nil {
		c.mu.Lock()
		c.snap.LastError = err.Error()
		c.mu.Unlock()
		c.emitState()
		return nil, err
	}

	lanIPs, wifiDirectIPs := discoverNetworkIPs()

	c.mu.Lock()
	c.snap.Devices = append([]audio.DeviceInfo(nil), devs...)
	c.snap.LocalIPs = lanIPs
	c.snap.WiFiDirectIPs = wifiDirectIPs
	c.snap.BluetoothReady = c.snap.Running && c.server != nil && bluetoothListeningFrom(c.server)

	// Resolve or auto-select Loopback device (excluding IsVirtualMic to avoid feedback loops).
	if c.snap.LoopbackDeviceID == "" && c.cfg.LoopbackDeviceID != "" {
		if d, ok := matchDevice(devs, c.cfg.LoopbackDeviceID); ok {
			c.snap.LoopbackDeviceID = d.ID
			c.snap.LoopbackDeviceName = d.Name
		}
	}
	if c.snap.LoopbackDeviceID == "" {
		for _, d := range devs {
			if d.IsDefault && !d.IsVirtualMic {
				c.snap.LoopbackDeviceID = d.ID
				c.snap.LoopbackDeviceName = d.Name
				break
			}
		}
	}
	if c.snap.LoopbackDeviceID == "" {
		for _, d := range devs {
			if !d.IsVirtualMic {
				c.snap.LoopbackDeviceID = d.ID
				c.snap.LoopbackDeviceName = d.Name
				break
			}
		}
	}
	if c.snap.LoopbackDeviceID == "" && len(devs) > 0 {
		c.snap.LoopbackDeviceID = devs[0].ID
		c.snap.LoopbackDeviceName = devs[0].Name
	} else if d, ok := matchDeviceByID(devs, c.snap.LoopbackDeviceID); ok {
		c.snap.LoopbackDeviceName = d.Name
	}

	// Resolve or auto-select Virtual Mic render output device.
	if c.snap.VirtualMicDeviceID == "" && c.cfg.VirtualMicDeviceID != "" {
		if d, ok := matchDevice(devs, c.cfg.VirtualMicDeviceID); ok {
			c.snap.VirtualMicDeviceID = d.ID
			c.snap.VirtualMicDeviceName = d.Name
		}
	}
	if c.snap.VirtualMicDeviceID == "" {
		for _, d := range devs {
			if d.IsVirtualMic {
				c.snap.VirtualMicDeviceID = d.ID
				c.snap.VirtualMicDeviceName = d.Name
				break
			}
		}
	}
	if d, ok := matchDeviceByID(devs, c.snap.VirtualMicDeviceID); ok {
		c.snap.VirtualMicDeviceName = d.Name
	}
	c.mu.Unlock()

	c.emitState()
	return devs, nil
}

// Start launches the TCP+UDP transport server. WASAPI loopback and virtual mic
// streams remain closed until a client actually connects (idle stream gating).
func (c *Controller) Start(ctx context.Context) error {
	c.mu.Lock()
	if c.snap.Running {
		c.mu.Unlock()
		return nil
	}

	srvCfg := transport.DefaultServerConfig()
	srvCfg.TCPAddr = fmt.Sprintf(":%d", c.cfg.TCPPort)
	srvCfg.UDPAddr = fmt.Sprintf(":%d", c.cfg.UDPPort)
	if c.cfg.ServerName != "" {
		srvCfg.ServerName = c.cfg.ServerName
	}

	srv := transport.NewServer(srvCfg, transport.ServerCallbacks{
		OnConnect:     c.handleConnect,
		OnDisconnect:  c.handleDisconnect,
		OnControl:     c.handleControl,
		OnUplinkAudio: c.handleUplinkAudio,
		OnStats:       c.handleStats,
	})

	runCtx, cancel := context.WithCancel(ctx)
	if err := srv.Start(runCtx); err != nil {
		cancel()
		c.snap.LastError = err.Error()
		c.mu.Unlock()
		c.emitState()
		return err
	}

	rmsDone := make(chan struct{})
	c.server = srv
	c.runCtx = runCtx
	c.cancel = cancel
	c.rmsDone = rmsDone
	c.snap.Running = true
	c.snap.TCPAddr = srv.TCPAddr()
	c.snap.UDPAddr = srv.UDPAddr()
	c.snap.UDPPort = srv.UDPPort()
	c.snap.LocalIPs, c.snap.WiFiDirectIPs = discoverNetworkIPs()
	c.snap.BluetoothReady = bluetoothListeningFrom(srv)
	c.snap.LastError = ""
	c.mu.Unlock()

	go c.rmsPollLoop(runCtx, rmsDone)

	c.emitState()
	return nil
}

// Stop gracefully shuts down the server, audio streams, downlink writer, and RMS polling loop.
func (c *Controller) Stop() error {
	c.mu.Lock()
	if !c.snap.Running {
		c.mu.Unlock()
		return nil
	}
	srv := c.server
	cancel := c.cancel
	rmsDone := c.rmsDone
	ds := c.downlink
	c.server = nil
	c.cancel = nil
	c.rmsDone = nil
	c.downlink = nil
	c.remoteMicDisabled = false
	c.remoteMicMuted = false
	c.snap.Running = false
	c.snap.BluetoothReady = false
	c.snap.Connected = false
	c.snap.SessionID = 0
	c.snap.DeviceName = ""
	c.snap.ClientVersion = ""
	c.snap.TransportMode = ""
	c.snap.RemoteAddr = ""
	c.snap.RTTMS = 0
	c.snap.UplinkLossPct = 0
	c.snap.DownlinkLossPct = 0
	c.snap.JitterMS = 0
	c.snap.UplinkRMS = 0
	c.snap.DownlinkRMS = 0
	c.snap.MicEnabled = !c.localMicDisabled
	c.snap.MicMuted = c.localMicMuted
	c.mu.Unlock()

	if ds != nil {
		close(ds.stop)
	}
	if cancel != nil {
		cancel()
	}

	var stopErr error
	if srv != nil {
		stopErr = srv.Stop()
	}
	if ds != nil {
		<-ds.done
	}
	if rmsDone != nil {
		<-rmsDone
	}
	_ = c.engine.Close()

	c.emitState()
	return stopErr
}

// SetupUSBTunnel configures `adb reverse tcp:<TCPPort> tcp:<TCPPort>` for USB TCP mode.
func (c *Controller) SetupUSBTunnel(ctx context.Context) (string, error) {
	if !c.adb.Available() {
		err := transport.ErrADBNotFound
		c.mu.Lock()
		c.snap.ADBAvailable = false
		c.snap.USBConnected = false
		c.snap.USBStatus = "ADB executable not found"
		c.snap.LastError = err.Error()
		c.mu.Unlock()
		c.emitState()
		return "", err
	}

	// Tear down any previous tunnel BEFORE creating the new one so cleanup never
	// removes the newly established reverse mapping.
	c.mu.Lock()
	prevCleanup := c.usbCleanup
	c.usbCleanup = nil
	c.mu.Unlock()
	if prevCleanup != nil {
		_ = prevCleanup()
	}

	serial, cleanup, err := c.adb.SetupTunnel(ctx, "", c.cfg.TCPPort)
	if err != nil {
		c.mu.Lock()
		c.snap.USBConnected = false
		c.snap.USBDeviceSerial = ""
		c.snap.USBStatus = "No online USB device"
		c.snap.LastError = err.Error()
		c.mu.Unlock()
		c.emitState()
		return "", err
	}

	c.mu.Lock()
	c.usbCleanup = cleanup
	c.snap.ADBAvailable = true
	c.snap.USBConnected = true
	c.snap.USBDeviceSerial = serial
	c.snap.USBStatus = fmt.Sprintf("Tunnel active (%s -> tcp:%d)", serial, c.cfg.TCPPort)
	c.snap.LastError = ""
	c.mu.Unlock()

	c.emitState()
	return serial, nil
}

// TeardownUSBTunnel removes any active ADB reverse tunnel established by this controller.
func (c *Controller) TeardownUSBTunnel() error {
	c.mu.Lock()
	cleanup := c.usbCleanup
	c.usbCleanup = nil
	c.snap.USBConnected = false
	c.snap.USBDeviceSerial = ""
	if c.snap.ADBAvailable {
		c.snap.USBStatus = "Idle"
	}
	c.mu.Unlock()

	var err error
	if cleanup != nil {
		err = cleanup()
	}
	c.emitState()
	return err
}

// SetLoopbackDevice selects the render endpoint used for PC speaker loopback capture.
func (c *Controller) SetLoopbackDevice(deviceIDOrName string) error {
	c.mu.Lock()
	dev, ok := matchDevice(c.snap.Devices, deviceIDOrName)
	if !ok && deviceIDOrName != "" {
		c.mu.Unlock()
		return fmt.Errorf("engine: loopback device %q not found", deviceIDOrName)
	}
	if ok {
		c.snap.LoopbackDeviceID = dev.ID
		c.snap.LoopbackDeviceName = dev.Name
	} else {
		c.snap.LoopbackDeviceID = ""
		c.snap.LoopbackDeviceName = "System Default"
	}
	connected := c.snap.Connected
	spkEnabled := c.snap.SpeakerEnabled
	id := c.snap.LoopbackDeviceID
	c.mu.Unlock()

	if connected && spkEnabled {
		if err := c.engine.StartLoopback(id, c.handleDownlinkPCM); err != nil {
			c.mu.Lock()
			c.snap.LastError = err.Error()
			c.mu.Unlock()
			c.emitState()
			return err
		}
	}
	c.emitState()
	return nil
}

// SetVirtualMicDevice selects the render endpoint used for mobile microphone playback.
func (c *Controller) SetVirtualMicDevice(deviceIDOrName string) error {
	c.mu.Lock()
	dev, ok := matchDevice(c.snap.Devices, deviceIDOrName)
	if !ok && deviceIDOrName != "" {
		c.mu.Unlock()
		return fmt.Errorf("engine: virtual mic device %q not found", deviceIDOrName)
	}
	if ok {
		c.snap.VirtualMicDeviceID = dev.ID
		c.snap.VirtualMicDeviceName = dev.Name
	} else {
		c.snap.VirtualMicDeviceID = ""
		c.snap.VirtualMicDeviceName = "Auto Virtual Mic"
	}
	connected := c.snap.Connected
	micEnabled := c.snap.MicEnabled
	id := c.snap.VirtualMicDeviceID
	c.mu.Unlock()

	if connected && micEnabled {
		if err := c.engine.StartVirtualMicOutput(id); err != nil {
			c.mu.Lock()
			c.snap.LastError = err.Error()
			c.mu.Unlock()
			c.emitState()
			return err
		}
	}
	c.emitState()
	return nil
}

// CycleLoopbackDevice switches to the next enumerated render endpoint for loopback capture.
func (c *Controller) CycleLoopbackDevice() error {
	c.mu.RLock()
	devs := append([]audio.DeviceInfo(nil), c.snap.Devices...)
	cur := c.snap.LoopbackDeviceID
	c.mu.RUnlock()

	if len(devs) == 0 {
		return nil
	}
	nextIdx := 0
	for i, d := range devs {
		if d.ID == cur {
			nextIdx = (i + 1) % len(devs)
			break
		}
	}
	return c.SetLoopbackDevice(devs[nextIdx].ID)
}

// CycleVirtualMicDevice switches to the next enumerated render endpoint for virtual mic output.
func (c *Controller) CycleVirtualMicDevice() error {
	c.mu.RLock()
	devs := append([]audio.DeviceInfo(nil), c.snap.Devices...)
	cur := c.snap.VirtualMicDeviceID
	c.mu.RUnlock()

	if len(devs) == 0 {
		return nil
	}
	nextIdx := 0
	for i, d := range devs {
		if d.ID == cur {
			nextIdx = (i + 1) % len(devs)
			break
		}
	}
	return c.SetVirtualMicDevice(devs[nextIdx].ID)
}

func (c *Controller) SetMicEnabled(enabled bool) {
	c.mu.Lock()
	c.localMicDisabled = !enabled
	if enabled {
		c.remoteMicDisabled = false
	}
	effectiveEnabled := !c.localMicDisabled && !c.remoteMicDisabled
	c.snap.MicEnabled = effectiveEnabled
	connected := c.snap.Connected
	virtID := c.snap.VirtualMicDeviceID
	c.mu.Unlock()

	if !effectiveEnabled {
		c.engine.StopVirtualMicOutput()
	} else if connected {
		if err := c.engine.StartVirtualMicOutput(virtID); err != nil {
			c.mu.Lock()
			c.snap.LastError = err.Error()
			c.mu.Unlock()
		}
	}
	c.syncControlToClient()
	c.emitState()
}

func (c *Controller) SetSpeakerEnabled(enabled bool) {
	c.mu.Lock()
	c.snap.SpeakerEnabled = enabled
	connected := c.snap.Connected
	loopID := c.snap.LoopbackDeviceID
	c.mu.Unlock()

	if !enabled {
		c.engine.StopLoopback()
	} else if connected {
		if err := c.engine.StartLoopback(loopID, c.handleDownlinkPCM); err != nil {
			c.mu.Lock()
			c.snap.LastError = err.Error()
			c.mu.Unlock()
		}
	}
	c.syncControlToClient()
	c.emitState()
}

func (c *Controller) SetMicMuted(muted bool) {
	c.mu.Lock()
	c.localMicMuted = muted
	if !muted {
		c.remoteMicMuted = false
	}
	effectiveMuted := c.localMicMuted || c.remoteMicMuted
	c.snap.MicMuted = effectiveMuted
	c.mu.Unlock()

	c.engine.SetMicMuted(effectiveMuted)
	c.syncControlToClient()
	c.emitState()
}

func (c *Controller) SetSpeakerMuted(muted bool) {
	c.mu.Lock()
	c.snap.SpeakerMuted = muted
	c.mu.Unlock()

	c.engine.SetSpeakerMuted(muted)
	c.syncControlToClient()
	c.emitState()
}

func (c *Controller) SetMicGainDB(db float64) {
	db = clampMicGainDB(db)
	c.mu.Lock()
	c.snap.MicGainDB = db
	c.mu.Unlock()

	// Android owns mic gain DSP; desktop syncs state only.
	c.syncControlToClient()
	c.emitState()
}

func (c *Controller) SetSpeakerVolume(vol float64) {
	vol = clampSpeakerVolume(vol)
	c.mu.Lock()
	c.snap.SpeakerVolume = vol
	c.mu.Unlock()

	// Android owns speaker volume DSP; desktop syncs state only.
	c.syncControlToClient()
	c.emitState()
}

// Close stops the server, releases audio devices, and tears down any USB tunnel.
func (c *Controller) Close() error {
	err1 := c.Stop()
	err2 := c.TeardownUSBTunnel()
	if err1 != nil {
		return err1
	}
	return err2
}

func (c *Controller) syncControlToClient() {
	c.mu.RLock()
	srv := c.server
	ctrl := &protocol.ControlPayload{
		MicEnabled:     c.snap.MicEnabled,
		SpeakerEnabled: c.snap.SpeakerEnabled,
		MicMuted:       c.snap.MicMuted,
		SpeakerMuted:   c.snap.SpeakerMuted,
		MicGainDB:      c.snap.MicGainDB,
		SpeakerVolume:  c.snap.SpeakerVolume,
	}
	c.mu.RUnlock()

	if srv != nil && srv.ActiveSession() != nil {
		_ = srv.SendControl(ctrl)
	}
}

func (c *Controller) runDownlinkWriter(ds *downlinkSession, sendFn func(pcm []byte, channels uint8, tsUS uint64) error) {
	defer close(ds.done)
	for {
		select {
		case <-ds.stop:
			return
		case frame := <-ds.ch:
			select {
			case <-ds.stop:
				return
			default:
			}
			if sendFn != nil {
				_ = sendFn(frame.pcm, frame.channels, frame.timestampUS)
			}
		}
	}
}

func (c *Controller) stopDownlinkSession() {
	c.mu.Lock()
	ds := c.downlink
	c.downlink = nil
	c.mu.Unlock()

	if ds != nil {
		close(ds.stop)
		<-ds.done
	}
}

func (c *Controller) handleConnect(sess *transport.SessionInfo) {
	if sess == nil {
		return
	}

	// Stop any previous session's downlink writer before creating a fresh one.
	c.stopDownlinkSession()

	c.mu.Lock()
	c.remoteMicDisabled = false
	c.remoteMicMuted = false
	c.snap.MicEnabled = !c.localMicDisabled
	c.snap.MicMuted = c.localMicMuted

	c.snap.Connected = true
	c.snap.SessionID = sess.SessionID
	c.snap.DeviceName = sess.DeviceName
	c.snap.ClientVersion = sess.ClientVersion
	c.snap.TransportMode = sess.Transport
	c.snap.RemoteAddr = sess.RemoteTCPAddr
	c.snap.LastError = ""

	ds := &downlinkSession{
		ch:   make(chan downlinkFrame, downlinkQueueCapacity),
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	c.downlink = ds

	sendFn := c.downlinkSendHook
	if sendFn == nil && c.server != nil {
		sendFn = c.server.SendDownlinkPCM
	}

	loopID := c.snap.LoopbackDeviceID
	virtID := c.snap.VirtualMicDeviceID
	micEnabled := c.snap.MicEnabled
	spkEnabled := c.snap.SpeakerEnabled
	micMuted := c.snap.MicMuted
	spkMuted := c.snap.SpeakerMuted
	c.mu.Unlock()

	go c.runDownlinkWriter(ds, sendFn)

	c.engine.SetMicMuted(micMuted)
	c.engine.SetSpeakerMuted(spkMuted)

	var audioErrs []string
	if spkEnabled {
		if err := c.engine.StartLoopback(loopID, c.handleDownlinkPCM); err != nil {
			audioErrs = append(audioErrs, fmt.Sprintf("loopback: %v", err))
		}
	} else {
		c.engine.StopLoopback()
	}
	if micEnabled {
		if err := c.engine.StartVirtualMicOutput(virtID); err != nil {
			audioErrs = append(audioErrs, fmt.Sprintf("virtual-mic: %v", err))
		}
	} else {
		c.engine.StopVirtualMicOutput()
	}
	if len(audioErrs) > 0 {
		c.mu.Lock()
		c.snap.LastError = strings.Join(audioErrs, "; ")
		c.mu.Unlock()
	}

	c.syncControlToClient()
	c.emitState()
}

func (c *Controller) handleDisconnect(sess *transport.SessionInfo, err error) {
	c.mu.Lock()
	if sess != nil && c.snap.SessionID != 0 && sess.SessionID != c.snap.SessionID {
		c.mu.Unlock()
		return
	}
	ds := c.downlink
	c.downlink = nil

	c.remoteMicDisabled = false
	c.remoteMicMuted = false
	c.snap.MicEnabled = !c.localMicDisabled
	c.snap.MicMuted = c.localMicMuted
	micMuted := c.snap.MicMuted

	c.snap.Connected = false
	c.snap.SessionID = 0
	c.snap.DeviceName = ""
	c.snap.ClientVersion = ""
	c.snap.TransportMode = ""
	c.snap.RemoteAddr = ""
	c.snap.RTTMS = 0
	c.snap.UplinkLossPct = 0
	c.snap.DownlinkLossPct = 0
	c.snap.JitterMS = 0
	c.snap.UplinkRMS = 0
	c.snap.DownlinkRMS = 0
	if err != nil {
		c.snap.LastError = err.Error()
	}
	c.mu.Unlock()

	c.engine.StopLoopback()
	c.engine.StopVirtualMicOutput()
	c.engine.SetMicMuted(micMuted)

	if ds != nil {
		close(ds.stop)
		<-ds.done
	}

	c.emitState()
}

func (c *Controller) handleControl(sess *transport.SessionInfo, ctrl *protocol.ControlPayload) {
	if ctrl == nil {
		return
	}
	c.mu.Lock()
	if sess != nil && c.snap.SessionID != 0 && sess.SessionID != c.snap.SessionID {
		c.mu.Unlock()
		return
	}
	prevMicEnabled := c.snap.MicEnabled
	prevSpkEnabled := c.snap.SpeakerEnabled
	connected := c.snap.Connected
	virtID := c.snap.VirtualMicDeviceID
	loopID := c.snap.LoopbackDeviceID

	// Record peer state while enforcing local desktop privacy authority:
	// an incoming remote snapshot must never unmute or re-enable a locally muted/disabled mic.
	c.remoteMicDisabled = !ctrl.MicEnabled
	c.remoteMicMuted = ctrl.MicMuted
	effectiveMicEnabled := !c.localMicDisabled && !c.remoteMicDisabled
	effectiveMicMuted := c.localMicMuted || c.remoteMicMuted

	c.snap.MicEnabled = effectiveMicEnabled
	c.snap.SpeakerEnabled = ctrl.SpeakerEnabled
	c.snap.MicMuted = effectiveMicMuted
	c.snap.SpeakerMuted = ctrl.SpeakerMuted
	c.snap.MicGainDB = clampMicGainDB(ctrl.MicGainDB)
	if ctrl.SpeakerVolume >= 0 {
		c.snap.SpeakerVolume = clampSpeakerVolume(ctrl.SpeakerVolume)
	}
	c.mu.Unlock()

	// Stop or start WASAPI streams when Mic/Speaker enabled state changes (strictly gated on Connected).
	if !effectiveMicEnabled {
		if prevMicEnabled {
			c.engine.StopVirtualMicOutput()
		}
	} else if !prevMicEnabled && connected {
		if err := c.engine.StartVirtualMicOutput(virtID); err != nil {
			c.mu.Lock()
			c.snap.LastError = err.Error()
			c.mu.Unlock()
		}
	}

	if !ctrl.SpeakerEnabled {
		if prevSpkEnabled {
			c.engine.StopLoopback()
		}
	} else if !prevSpkEnabled && connected {
		if err := c.engine.StartLoopback(loopID, c.handleDownlinkPCM); err != nil {
			c.mu.Lock()
			c.snap.LastError = err.Error()
			c.mu.Unlock()
		}
	}

	c.engine.SetMicMuted(effectiveMicMuted)
	c.engine.SetSpeakerMuted(ctrl.SpeakerMuted)
	c.emitState()
}

func (c *Controller) handleUplinkAudio(sess *transport.SessionInfo, pkt *protocol.AudioPacket) {
	if pkt == nil || len(pkt.Payload) == 0 || pkt.IsOpus() {
		return
	}
	c.mu.RLock()
	if sess != nil && c.snap.SessionID != 0 && sess.SessionID != c.snap.SessionID {
		c.mu.RUnlock()
		return
	}
	enabled := c.snap.Connected && c.snap.MicEnabled && !c.snap.MicMuted && !c.localMicDisabled && !c.localMicMuted
	c.mu.RUnlock()
	if !enabled {
		return
	}
	c.engine.WriteUplinkPCM(pkt.Payload, int(pkt.Channels))
}

func (c *Controller) handleDownlinkPCM(pcm []byte) {
	if len(pcm) == 0 {
		return
	}
	c.mu.RLock()
	ds := c.downlink
	enabled := c.snap.Connected && c.snap.SpeakerEnabled && !c.snap.SpeakerMuted
	c.mu.RUnlock()

	if !enabled || ds == nil {
		return
	}
	// Copy PCM bytes because WASAPI reuses its capture scratch buffer across callbacks.
	buf := make([]byte, len(pcm))
	copy(buf, pcm)
	// Forward raw PCM16LE without scaling; Android owns speaker volume DSP.
	ds.enqueue(downlinkFrame{
		pcm:         buf,
		channels:    audio.LoopbackChannels,
		timestampUS: uint64(time.Now().UnixMicro()),
	})
}

func (c *Controller) handleStats(sess *transport.SessionInfo, stats *protocol.StatsPayload) {
	if stats == nil {
		return
	}
	c.mu.Lock()
	if sess != nil && c.snap.SessionID != 0 && sess.SessionID != c.snap.SessionID {
		c.mu.Unlock()
		return
	}
	c.snap.RTTMS = stats.RTTMS
	c.snap.UplinkLossPct = stats.UplinkLossPct
	c.snap.DownlinkLossPct = stats.DownlinkLossPct
	c.snap.JitterMS = stats.UplinkJitterMS
	if stats.UplinkRMS > 0 {
		c.snap.UplinkRMS = stats.UplinkRMS
	}
	if stats.DownlinkRMS > 0 {
		c.snap.DownlinkRMS = stats.DownlinkRMS
	}
	c.mu.Unlock()

	c.emitState()
}

func (c *Controller) rmsPollLoop(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.mu.RLock()
			connected := c.snap.Connected
			c.mu.RUnlock()
			if !connected {
				continue
			}

			ul := c.engine.UplinkRMS()
			dl := c.engine.DownlinkRMS()

			c.mu.Lock()
			if !c.snap.Connected {
				c.mu.Unlock()
				continue
			}
			changed := ul != c.snap.UplinkRMS || dl != c.snap.DownlinkRMS
			if changed {
				c.snap.UplinkRMS = ul
				c.snap.DownlinkRMS = dl
			}
			c.mu.Unlock()

			if changed {
				c.emitState()
			}
		}
	}
}

func matchDeviceByID(devs []audio.DeviceInfo, id string) (audio.DeviceInfo, bool) {
	if id == "" {
		return audio.DeviceInfo{}, false
	}
	for _, d := range devs {
		if d.ID == id {
			return d, true
		}
	}
	return audio.DeviceInfo{}, false
}

func matchDevice(devs []audio.DeviceInfo, query string) (audio.DeviceInfo, bool) {
	if query == "" {
		return audio.DeviceInfo{}, false
	}
	if d, ok := matchDeviceByID(devs, query); ok {
		return d, true
	}
	lower := strings.ToLower(strings.TrimSpace(query))
	for _, d := range devs {
		if strings.ToLower(d.Name) == lower {
			return d, true
		}
	}
	for _, d := range devs {
		if strings.Contains(strings.ToLower(d.Name), lower) {
			return d, true
		}
	}
	return audio.DeviceInfo{}, false
}

func isWiFiDirectOrHotspotIP(ip net.IP) bool {
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	return v4[0] == 192 && v4[1] == 168 && (v4[2] == 49 || v4[2] == 137)
}

func classifyIPv4Addrs(raw []net.IP) (lanIPs []string, wifiDirectIPs []string) {
	seenLAN := make(map[string]struct{}, len(raw))
	seenWD := make(map[string]struct{}, 2)
	for _, ip := range raw {
		if ip == nil {
			continue
		}
		v4 := ip.To4()
		if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
			continue
		}
		s := v4.String()
		if isWiFiDirectOrHotspotIP(v4) {
			if _, dup := seenWD[s]; !dup {
				seenWD[s] = struct{}{}
				wifiDirectIPs = append(wifiDirectIPs, s)
			}
			continue
		}
		if _, dup := seenLAN[s]; !dup {
			seenLAN[s] = struct{}{}
			lanIPs = append(lanIPs, s)
		}
	}
	return lanIPs, wifiDirectIPs
}

func discoverNetworkIPs() (lanIPs []string, wifiDirectIPs []string) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, nil
	}
	raw := make([]net.IP, 0, 8)
	for _, iface := range ifaces {
		if (iface.Flags&net.FlagUp) == 0 || (iface.Flags&net.FlagLoopback) != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP == nil {
				continue
			}
			raw = append(raw, ipNet.IP)
		}
	}
	return classifyIPv4Addrs(raw)
}

func discoverLocalIPs() []string {
	lanIPs, _ := discoverNetworkIPs()
	return lanIPs
}

func discoverWiFiDirectIPs() []string {
	_, wifiDirectIPs := discoverNetworkIPs()
	return wifiDirectIPs
}

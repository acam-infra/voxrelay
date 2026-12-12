package transport

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/acam-infra/voxrelay/desktop/internal/protocol"
)

var (
	ErrNoActiveSession = errors.New("transport: no active client session")
	ErrUDPPeerNotReady = errors.New("transport: client UDP address not yet learned")
)

const (
	defaultPongTimeout     = 4 * time.Second
	defaultPlayoutIdleTime = 500 * time.Millisecond
	maxTCPTransitDiffUS    = 500_000.0
)

// ServerConfig configures the full-duplex TCP+UDP VoxRelay transport server.
type ServerConfig struct {
	TCPAddr          string
	UDPAddr          string
	ServerName       string
	SampleRate       int
	MicChannels      int
	SpeakerChannels  int
	FrameMS          int
	EnableFEC        bool
	PingInterval     time.Duration
	PongTimeout      time.Duration
	StatsInterval    time.Duration
	HandshakeTimeout time.Duration
	DisableBluetooth bool
	DisableDiscovery bool
	DiscoveryPort    int
}

// DefaultServerConfig returns production defaults matching Wire Protocol v1.
func DefaultServerConfig() ServerConfig {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "VoxRelay-Desktop"
	}
	return ServerConfig{
		TCPAddr:          fmt.Sprintf(":%d", protocol.DefaultTCPPort),
		UDPAddr:          fmt.Sprintf(":%d", protocol.DefaultUDPPort),
		ServerName:       host,
		SampleRate:       protocol.DefaultSampleRate,
		MicChannels:      protocol.DefaultMicChannels,
		SpeakerChannels:  protocol.DefaultSpeakerChannels,
		FrameMS:          protocol.DefaultFrameMS,
		EnableFEC:        true,
		PingInterval:     500 * time.Millisecond,
		PongTimeout:      defaultPongTimeout,
		StatsInterval:    1 * time.Second,
		HandshakeTimeout: 5 * time.Second,
		DiscoveryPort:    protocol.DefaultDiscoveryPort,
	}
}

// ServerCallbacks receives session lifecycle, control, audio, and telemetry events.
type ServerCallbacks struct {
	OnConnect     func(sess *SessionInfo)
	OnDisconnect  func(sess *SessionInfo, err error)
	OnControl     func(sess *SessionInfo, ctrl *protocol.ControlPayload)
	OnUplinkAudio func(sess *SessionInfo, pkt *protocol.AudioPacket)
	OnStats       func(sess *SessionInfo, stats *protocol.StatsPayload)
}

// SessionInfo is an immutable snapshot of a connected mobile client session.
type SessionInfo struct {
	SessionID       uint32
	DeviceName      string
	ClientVersion   string
	Transport       string
	RemoteTCPAddr   string
	RemoteUDPAddr   string
	SampleRate      int
	MicChannels     int
	SpeakerChannels int
	FrameMS         int
	MicEnabled      bool
	SpeakerEnabled  bool
}

// Server manages the TCP control/audio listener, UDP audio socket, and active mobile session.
type Server struct {
	cfg ServerConfig
	cb  ServerCallbacks

	mu        sync.RWMutex
	tcpLn     net.Listener
	tcpPort   int
	udpConn   *net.UDPConn
	udpPort   int
	btLn      net.Listener
	btErr     error
	discovery *discoveryResponder
	active    *clientSession
	inFlight  map[net.Conn]struct{}
	running   bool
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	stopOnce  sync.Once
}

// NewServer creates a new VoxRelay full-duplex transport server.
func NewServer(cfg ServerConfig, cb ServerCallbacks) *Server {
	def := DefaultServerConfig()
	if cfg.TCPAddr == "" {
		cfg.TCPAddr = def.TCPAddr
	}
	if cfg.UDPAddr == "" {
		cfg.UDPAddr = def.UDPAddr
	}
	if cfg.ServerName == "" {
		cfg.ServerName = def.ServerName
	}
	if cfg.SampleRate <= 0 {
		cfg.SampleRate = def.SampleRate
	}
	if cfg.MicChannels <= 0 {
		cfg.MicChannels = def.MicChannels
	}
	if cfg.SpeakerChannels <= 0 {
		cfg.SpeakerChannels = def.SpeakerChannels
	}
	if cfg.FrameMS <= 0 {
		cfg.FrameMS = def.FrameMS
	}
	if cfg.PingInterval <= 0 {
		cfg.PingInterval = def.PingInterval
	}
	if cfg.PongTimeout <= 0 {
		cfg.PongTimeout = def.PongTimeout
	}
	if cfg.StatsInterval <= 0 {
		cfg.StatsInterval = def.StatsInterval
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = def.HandshakeTimeout
	}
	if cfg.DiscoveryPort == 0 {
		cfg.DiscoveryPort = def.DiscoveryPort
	}
	return &Server{
		cfg:      cfg,
		cb:       cb,
		inFlight: make(map[net.Conn]struct{}),
	}
}

// Start binds the TCP and UDP sockets and starts accepting mobile client connections.
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return errors.New("transport: server already running")
	}

	tcpLn, err := net.Listen("tcp", s.cfg.TCPAddr)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("transport: listen tcp %s: %w", s.cfg.TCPAddr, err)
	}

	udpAddr, err := net.ResolveUDPAddr("udp", s.cfg.UDPAddr)
	if err != nil {
		_ = tcpLn.Close()
		s.mu.Unlock()
		return fmt.Errorf("transport: resolve udp %s: %w", s.cfg.UDPAddr, err)
	}
	udpConn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		_ = tcpLn.Close()
		s.mu.Unlock()
		return fmt.Errorf("transport: listen udp %s: %w", s.cfg.UDPAddr, err)
	}
	_ = udpConn.SetReadBuffer(256 * 1024)
	_ = udpConn.SetWriteBuffer(256 * 1024)

	var btLn net.Listener
	var btErr error
	if !s.cfg.DisableBluetooth {
		btLn, btErr = listenBluetoothRFCOMM()
	}

	runCtx, cancel := context.WithCancel(ctx)
	s.tcpLn = tcpLn
	if tcpAddr, ok := tcpLn.Addr().(*net.TCPAddr); ok {
		s.tcpPort = tcpAddr.Port
	}
	s.udpConn = udpConn
	s.udpPort = udpConn.LocalAddr().(*net.UDPAddr).Port
	s.btLn = btLn
	s.btErr = btErr
	if s.inFlight == nil {
		s.inFlight = make(map[net.Conn]struct{})
	}
	s.cancel = cancel
	s.running = true

	var disc *discoveryResponder
	if !s.cfg.DisableDiscovery {
		discPort := s.cfg.DiscoveryPort
		if discPort < 0 {
			discPort = 0
		}
		if d, err := startDiscoveryResponder(discPort, s.discoveryInfo); err == nil {
			disc = d
			s.discovery = d
		}
	}
	s.mu.Unlock()

	s.wg.Add(2)
	go s.acceptTCPLoop(runCtx)
	go s.readUDPLoop(runCtx)

	if btLn != nil {
		s.wg.Add(1)
		go s.acceptBTLoop(runCtx, btLn)
	}
	if disc != nil {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			disc.serve(runCtx)
		}()
	}

	go func() {
		<-runCtx.Done()
		_ = s.Stop()
	}()

	return nil
}

// Stop gracefully shuts down listeners, active session, in-flight handshakes, and background goroutines.
func (s *Server) Stop() error {
	var stopErr error
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.running = false
		cancel := s.cancel
		tcpLn := s.tcpLn
		udpConn := s.udpConn
		btLn := s.btLn
		s.btLn = nil
		disc := s.discovery
		s.discovery = nil
		active := s.active
		s.active = nil
		inFlight := make([]net.Conn, 0, len(s.inFlight))
		for c := range s.inFlight {
			inFlight = append(inFlight, c)
		}
		clear(s.inFlight)
		s.mu.Unlock()

		if cancel != nil {
			cancel()
		}
		if active != nil {
			active.close()
		}
		for _, c := range inFlight {
			_ = c.Close()
		}
		if tcpLn != nil {
			if err := tcpLn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				stopErr = err
			}
		}
		if udpConn != nil {
			if err := udpConn.Close(); err != nil && !errors.Is(err, net.ErrClosed) && stopErr == nil {
				stopErr = err
			}
		}
		if btLn != nil {
			if err := btLn.Close(); err != nil && !errors.Is(err, net.ErrClosed) && stopErr == nil {
				stopErr = err
			}
		}
		if disc != nil {
			if err := disc.close(); err != nil && !errors.Is(err, net.ErrClosed) && stopErr == nil {
				stopErr = err
			}
		}
		s.wg.Wait()
	})
	return stopErr
}

// TCPAddr returns the bound TCP listener address, or empty string if not started.
func (s *Server) TCPAddr() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.tcpLn == nil {
		return ""
	}
	return s.tcpLn.Addr().String()
}

// UDPAddr returns the bound UDP socket address, or empty string if not started.
func (s *Server) UDPAddr() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.udpConn == nil {
		return ""
	}
	return s.udpConn.LocalAddr().String()
}

// TCPPort returns the bound TCP port number.
func (s *Server) TCPPort() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tcpPort
}

// UDPPort returns the bound UDP port number.
func (s *Server) UDPPort() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.udpPort
}

// DiscoveryPort returns the bound UDP discovery responder port, or 0 if discovery is disabled or unavailable.
func (s *Server) DiscoveryPort() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.discovery == nil {
		return 0
	}
	return s.discovery.port
}

// BluetoothListening reports whether the Bluetooth Classic RFCOMM listener is currently active.
func (s *Server) BluetoothListening() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.running && s.btLn != nil
}

func (s *Server) discoveryInfo() DiscoveryResponse {
	s.mu.RLock()
	host := s.cfg.ServerName
	tcpPort := s.tcpPort
	udpPort := s.udpPort
	bt := s.running && s.btLn != nil
	s.mu.RUnlock()
	return DiscoveryResponse{
		Service:   "voxrelay",
		Hostname:  host,
		TCPPort:   tcpPort,
		UDPPort:   udpPort,
		Bluetooth: bt,
	}
}

// ActiveSession returns a snapshot of the currently connected client session, or nil.
func (s *Server) ActiveSession() *SessionInfo {
	s.mu.RLock()
	sess := s.active
	s.mu.RUnlock()
	if sess == nil {
		return nil
	}
	return sess.snapshot()
}

// SendControl transmits a control payload to the active mobile client.
func (s *Server) SendControl(ctrl *protocol.ControlPayload) error {
	s.mu.RLock()
	sess := s.active
	s.mu.RUnlock()
	if sess == nil {
		return ErrNoActiveSession
	}
	return sess.sendControl(ctrl)
}

// SendDownlinkPCM wraps raw PCM16LE bytes into a downlink AudioPacket (plus 4+1 XOR FEC when enabled in UDP mode)
// and transmits it over UDP or TCP depending on the negotiated session transport mode.
func (s *Server) SendDownlinkPCM(pcm []byte, channels uint8, timestampUS uint64) error {
	s.mu.RLock()
	sess := s.active
	s.mu.RUnlock()
	if sess == nil {
		return ErrNoActiveSession
	}
	return sess.sendDownlinkPCM(pcm, channels, timestampUS)
}

func (s *Server) acceptTCPLoop(ctx context.Context) {
	defer s.wg.Done()
	for {
		conn, err := s.tcpLn.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
			_ = tc.SetKeepAlive(true)
			_ = tc.SetKeepAlivePeriod(15 * time.Second)
		}
		s.mu.Lock()
		if !s.running {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		if s.inFlight == nil {
			s.inFlight = make(map[net.Conn]struct{})
		}
		s.inFlight[conn] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go s.handleTCPConn(ctx, conn)
	}
}

func (s *Server) acceptBTLoop(ctx context.Context, btLn net.Listener) {
	defer s.wg.Done()
	for {
		conn, err := btLn.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		s.mu.Lock()
		if !s.running {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		if s.inFlight == nil {
			s.inFlight = make(map[net.Conn]struct{})
		}
		s.inFlight[conn] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go s.handleTCPConn(ctx, conn)
	}
}

func isReliableStreamTransport(mode string) bool {
	return mode == protocol.TransportTCP || mode == protocol.TransportBluetooth
}

func (s *Server) handleTCPConn(ctx context.Context, conn net.Conn) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.inFlight, conn)
		s.mu.Unlock()
	}()

	sr := protocol.NewStreamReader(conn)
	sw := protocol.NewStreamWriter(conn)

	_ = conn.SetReadDeadline(time.Now().Add(s.cfg.HandshakeTimeout))
	frame, err := sr.ReadFrame()
	if err != nil {
		_ = conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	if frame.Kind != protocol.FrameKindControl || frame.Control.Type != protocol.MsgTypeHello {
		_ = conn.Close()
		return
	}

	var hello protocol.HelloPayload
	if err := frame.Control.UnmarshalPayload(&hello); err != nil {
		_ = conn.Close()
		return
	}

	transportMode := protocol.TransportUDP
	switch hello.Transport {
	case protocol.TransportTCP:
		transportMode = protocol.TransportTCP
	case protocol.TransportWiFiDirect:
		transportMode = protocol.TransportWiFiDirect
	case protocol.TransportBluetooth:
		transportMode = protocol.TransportBluetooth
	default:
		if conn.RemoteAddr() != nil && conn.RemoteAddr().Network() == "bt-rfcomm" {
			transportMode = protocol.TransportBluetooth
		}
	}
	sampleRate := s.cfg.SampleRate
	if hello.SampleRate > 0 {
		sampleRate = hello.SampleRate
	}
	micCh := s.cfg.MicChannels
	if hello.MicChannels == 1 || hello.MicChannels == 2 {
		micCh = hello.MicChannels
	}
	spkCh := s.cfg.SpeakerChannels
	if hello.SpeakerChannels == 1 || hello.SpeakerChannels == 2 {
		spkCh = hello.SpeakerChannels
	}
	frameMS := s.cfg.FrameMS
	if hello.FrameMS > 0 {
		frameMS = hello.FrameMS
	}

	sessID := generateSessionID()
	ack := protocol.HelloAckPayload{
		SessionID:       sessID,
		Accepted:        true,
		UDPPort:         s.UDPPort(),
		SampleRate:      sampleRate,
		MicChannels:     micCh,
		SpeakerChannels: spkCh,
		FrameMS:         frameMS,
		Transport:       transportMode,
		ServerName:      s.cfg.ServerName,
	}

	sess := newClientSession(ctx, s, conn, sr, sw, sessID, hello, ack)

	ackEnv, err := protocol.NewControlEnvelope(protocol.MsgTypeHelloAck, sess.nextCtrlSeq(), time.Now().UnixMicro(), ack)
	if err != nil {
		_ = conn.Close()
		return
	}
	if err := sw.WriteControl(ackEnv); err != nil {
		_ = conn.Close()
		return
	}

	// Replace any previous active session unless the server is shutting down.
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		sess.close()
		return
	}
	prev := s.active
	s.active = sess
	s.mu.Unlock()
	if prev != nil {
		prev.close()
	}

	if s.cb.OnConnect != nil {
		s.cb.OnConnect(sess.snapshot())
	}

	disconnectErr := sess.run()

	s.mu.Lock()
	if s.active == sess {
		s.active = nil
	}
	s.mu.Unlock()

	if s.cb.OnDisconnect != nil {
		s.cb.OnDisconnect(sess.snapshot(), disconnectErr)
	}
}

func (s *Server) readUDPLoop(ctx context.Context) {
	defer s.wg.Done()
	buf := make([]byte, protocol.AudioHeaderSize+protocol.MaxAudioPayload+64)
	for {
		n, remoteAddr, err := s.udpConn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		pkt, err := protocol.DecodeAudioPacket(buf[:n])
		if err != nil {
			continue
		}

		s.mu.RLock()
		sess := s.active
		s.mu.RUnlock()
		if sess == nil || pkt.SessionID != sess.id {
			continue
		}

		// Automatically learn/refresh the client's UDP 4-tuple from uplink/punch packets.
		sess.setUDPPeer(remoteAddr)

		// Zero-length non-FEC packet is a UDP NAT punch/keepalive packet.
		if len(pkt.Payload) == 0 && !pkt.IsFEC() {
			continue
		}
		sess.handleUplinkPacket(pkt)
	}
}

type clientSession struct {
	server *Server
	id     uint32
	conn   net.Conn
	sr     *protocol.StreamReader
	sw     *protocol.StreamWriter

	ctx    context.Context
	cancel context.CancelFunc

	infoMu sync.RWMutex
	info   SessionInfo
	peer   *net.UDPAddr

	ctrlSeq    atomic.Uint64
	lastPongNS atomic.Int64

	// Downlink sending state.
	dlMu     sync.Mutex
	dlSeq    uint32
	dlFEC    *protocol.FECEncoder
	dlUDPBuf []byte
	dlRMS    float64

	// Uplink jitter buffer (UDP mode) and telemetry state.
	ulJB            *protocol.JitterBuffer
	ulWakeCh        chan struct{}
	ulMu            sync.Mutex
	ulInitialized   bool
	ulBaseSeq       uint32
	ulHighestSeq    uint32
	ulReceived      uint64
	ulHasTiming     bool
	ulLastArrivalUS int64
	ulLastPacketTS  uint64
	ulJitterUS      float64
	ulRMS           float64

	// RTT & client-reported stats.
	statMu          sync.Mutex
	rttMS           float64
	hasRTT          bool
	downlinkLossPct float64
	downlinkRMS     float64
}

func newClientSession(
	parent context.Context,
	server *Server,
	conn net.Conn,
	sr *protocol.StreamReader,
	sw *protocol.StreamWriter,
	id uint32,
	hello protocol.HelloPayload,
	ack protocol.HelloAckPayload,
) *clientSession {
	ctx, cancel := context.WithCancel(parent)

	// Disable FEC in reliable stream modes (TCP / Bluetooth RFCOMM) because the transport
	// already provides reliable, in-order delivery.
	reliableStream := isReliableStreamTransport(ack.Transport)
	enableFEC := server.cfg.EnableFEC && !reliableStream

	var dlFEC *protocol.FECEncoder
	if enableFEC {
		dlFEC = protocol.NewFECEncoder(protocol.DefaultFECGroupSize)
	}

	var ulJB *protocol.JitterBuffer
	var ulWakeCh chan struct{}
	if !reliableStream {
		frameDur := time.Duration(ack.FrameMS) * time.Millisecond
		if frameDur <= 0 {
			frameDur = time.Duration(protocol.DefaultFrameMS) * time.Millisecond
		}
		jbCfg := protocol.DefaultJitterConfig()
		jbCfg.FrameDuration = frameDur
		jbCfg.EnableFEC = enableFEC
		ulJB = protocol.NewJitterBuffer(jbCfg)
		ulWakeCh = make(chan struct{}, 1)
	}

	cs := &clientSession{
		server: server,
		id:     id,
		conn:   conn,
		sr:     sr,
		sw:     sw,
		ctx:    ctx,
		cancel: cancel,
		info: SessionInfo{
			SessionID:       id,
			DeviceName:      hello.DeviceName,
			ClientVersion:   hello.ClientVersion,
			Transport:       ack.Transport,
			RemoteTCPAddr:   conn.RemoteAddr().String(),
			SampleRate:      ack.SampleRate,
			MicChannels:     ack.MicChannels,
			SpeakerChannels: ack.SpeakerChannels,
			FrameMS:         ack.FrameMS,
			MicEnabled:      hello.MicEnabled,
			SpeakerEnabled:  hello.SpeakerEnabled,
		},
		dlFEC:    dlFEC,
		dlUDPBuf: make([]byte, protocol.AudioHeaderSize+protocol.MaxAudioPayload),
		ulJB:     ulJB,
		ulWakeCh: ulWakeCh,
	}
	cs.lastPongNS.Store(time.Now().UnixNano())
	return cs
}

func (cs *clientSession) nextCtrlSeq() uint64 {
	return cs.ctrlSeq.Add(1)
}

func (cs *clientSession) snapshot() *SessionInfo {
	cs.infoMu.RLock()
	cp := cs.info
	cs.infoMu.RUnlock()
	return &cp
}

func (cs *clientSession) setUDPPeer(addr *net.UDPAddr) {
	if addr == nil {
		return
	}
	cs.infoMu.Lock()
	if cs.peer == nil || cs.peer.Port != addr.Port || !cs.peer.IP.Equal(addr.IP) {
		cp := &net.UDPAddr{
			IP:   append(net.IP(nil), addr.IP...),
			Port: addr.Port,
			Zone: addr.Zone,
		}
		cs.peer = cp
		cs.info.RemoteUDPAddr = cp.String()
	}
	cs.infoMu.Unlock()
}

func (cs *clientSession) getUDPPeer() *net.UDPAddr {
	cs.infoMu.RLock()
	p := cs.peer
	cs.infoMu.RUnlock()
	return p
}

func (cs *clientSession) close() {
	cs.cancel()
	_ = cs.conn.Close()
}

func (cs *clientSession) run() error {
	var loopWG sync.WaitGroup
	loopWG.Add(2)
	go func() {
		defer loopWG.Done()
		cs.pingLoop()
	}()
	go func() {
		defer loopWG.Done()
		cs.statsLoop()
	}()
	if cs.ulJB != nil {
		loopWG.Add(1)
		go func() {
			defer loopWG.Done()
			cs.ulPlayoutLoop()
		}()
	}

	readErr := cs.readTCPLoop()
	cs.close()
	loopWG.Wait()
	if errors.Is(readErr, io.EOF) || errors.Is(readErr, net.ErrClosed) {
		return nil
	}
	return readErr
}

func (cs *clientSession) readTCPLoop() error {
	for {
		frame, err := cs.sr.ReadFrame()
		if err != nil {
			return err
		}
		switch frame.Kind {
		case protocol.FrameKindControl:
			cs.handleControlFrame(frame.Control)
		case protocol.FrameKindAudio:
			if frame.Audio.SessionID != cs.id {
				continue
			}
			if len(frame.Audio.Payload) == 0 && !frame.Audio.IsFEC() {
				continue
			}
			cs.handleUplinkPacket(frame.Audio)
		}
	}
}

func (cs *clientSession) handleControlFrame(env *protocol.ControlEnvelope) {
	switch env.Type {
	case protocol.MsgTypeControl:
		var ctrl protocol.ControlPayload
		if err := env.UnmarshalPayload(&ctrl); err != nil {
			return
		}
		cs.infoMu.Lock()
		cs.info.MicEnabled = ctrl.MicEnabled
		cs.info.SpeakerEnabled = ctrl.SpeakerEnabled
		cs.infoMu.Unlock()
		if cs.server.cb.OnControl != nil {
			cs.server.cb.OnControl(cs.snapshot(), &ctrl)
		}

	case protocol.MsgTypePing:
		var pp protocol.PingPongPayload
		if err := env.UnmarshalPayload(&pp); err != nil {
			return
		}
		pp.ServerTsUS = time.Now().UnixMicro()
		pongEnv, err := protocol.NewControlEnvelope(protocol.MsgTypePong, cs.nextCtrlSeq(), pp.ServerTsUS, pp)
		if err == nil {
			_ = cs.sw.WriteControl(pongEnv)
		}

	case protocol.MsgTypePong:
		cs.lastPongNS.Store(time.Now().UnixNano())
		var pp protocol.PingPongPayload
		if err := env.UnmarshalPayload(&pp); err != nil || pp.ClientTsUS <= 0 {
			return
		}
		nowUS := time.Now().UnixMicro()
		if nowUS >= pp.ClientTsUS {
			sampleMS := float64(nowUS-pp.ClientTsUS) / 1000.0
			cs.statMu.Lock()
			if !cs.hasRTT {
				cs.rttMS = sampleMS
				cs.hasRTT = true
			} else {
				cs.rttMS = cs.rttMS*0.8 + sampleMS*0.2
			}
			cs.statMu.Unlock()
		}

	case protocol.MsgTypeStats:
		var st protocol.StatsPayload
		if err := env.UnmarshalPayload(&st); err != nil {
			return
		}
		cs.statMu.Lock()
		cs.downlinkLossPct = st.DownlinkLossPct
		if st.DownlinkRMS > 0 {
			cs.downlinkRMS = st.DownlinkRMS
		}
		cs.statMu.Unlock()
	}
}

func (cs *clientSession) handleUplinkPacket(pkt *protocol.AudioPacket) {
	if cs.ulJB != nil {
		if !pkt.IsFEC() && !pkt.IsOpus() {
			rms := pcm16RMS(pkt.Payload)
			cs.ulMu.Lock()
			cs.ulRMS = rms
			cs.ulMu.Unlock()
		}
		cs.ulJB.Push(pkt)
		select {
		case cs.ulWakeCh <- struct{}{}:
		default:
		}
		return
	}

	// TCP mode: reliable, in-order delivery with FEC disabled.
	if pkt.IsFEC() {
		return
	}

	nowUS := time.Now().UnixMicro()
	cs.ulMu.Lock()
	cs.ulReceived++
	if !cs.ulInitialized {
		cs.ulInitialized = true
		cs.ulBaseSeq = pkt.Seq
		cs.ulHighestSeq = pkt.Seq
	} else if int32(pkt.Seq-cs.ulHighestSeq) > 0 {
		cs.ulHighestSeq = pkt.Seq
	}
	if !cs.ulHasTiming {
		cs.ulHasTiming = true
		cs.ulLastArrivalUS = nowUS
		cs.ulLastPacketTS = pkt.TimestampUS
	} else {
		dArr := float64(nowUS - cs.ulLastArrivalUS)
		dTS := float64(int64(pkt.TimestampUS) - int64(cs.ulLastPacketTS))
		rawDiff := dArr - dTS
		if rawDiff > maxTCPTransitDiffUS {
			rawDiff = maxTCPTransitDiffUS
		} else if rawDiff < -maxTCPTransitDiffUS {
			rawDiff = -maxTCPTransitDiffUS
		}
		cs.ulJitterUS += (math.Abs(rawDiff) - cs.ulJitterUS) / 16.0
		cs.ulLastArrivalUS = nowUS
		cs.ulLastPacketTS = pkt.TimestampUS
	}
	if !pkt.IsOpus() {
		cs.ulRMS = pcm16RMS(pkt.Payload)
	}
	cs.ulMu.Unlock()

	if cs.server.cb.OnUplinkAudio != nil {
		cs.server.cb.OnUplinkAudio(cs.snapshot(), pkt)
	}
}

// ulPlayoutLoop drives the uplink JitterBuffer at the negotiated frame cadence (default 5ms)
// only while uplink audio is actively flowing, parking with zero timer wakeups when silent/mic-off.
func (cs *clientSession) ulPlayoutLoop() {
	frameDur := time.Duration(cs.info.FrameMS) * time.Millisecond
	if frameDur <= 0 {
		frameDur = time.Duration(protocol.DefaultFrameMS) * time.Millisecond
	}
	idleThreshold := int(defaultPlayoutIdleTime / frameDur)
	if idleThreshold < 10 {
		idleThreshold = 10
	}

	for {
		// Park with zero CPU wakeups until uplink packets arrive.
		select {
		case <-cs.ctx.Done():
			return
		case <-cs.ulWakeCh:
		}

		ticker := time.NewTicker(frameDur)
		emptyTicks := 0
		active := true
		for active {
			select {
			case <-cs.ctx.Done():
				ticker.Stop()
				return
			case <-cs.ulWakeCh:
				emptyTicks = 0
			case <-ticker.C:
				pkt, ok := cs.ulJB.Pop()
				if ok && pkt != nil {
					emptyTicks = 0
					if cs.server.cb.OnUplinkAudio != nil {
						cs.server.cb.OnUplinkAudio(cs.snapshot(), pkt)
					}
				} else {
					emptyTicks++
					if emptyTicks >= idleThreshold {
						ticker.Stop()
						active = false
					}
				}
			}
		}
	}
}

func (cs *clientSession) sendControl(ctrl *protocol.ControlPayload) error {
	env, err := protocol.NewControlEnvelope(protocol.MsgTypeControl, cs.nextCtrlSeq(), time.Now().UnixMicro(), ctrl)
	if err != nil {
		return err
	}
	return cs.sw.WriteControl(env)
}

func (cs *clientSession) sendDownlinkPCM(pcm []byte, channels uint8, timestampUS uint64) error {
	if timestampUS == 0 {
		timestampUS = uint64(time.Now().UnixMicro())
	}

	cs.dlMu.Lock()
	defer cs.dlMu.Unlock()

	pkt := &protocol.AudioPacket{
		Version:     protocol.ProtocolVersion,
		Flags:       protocol.FlagDownlink,
		Channels:    channels,
		SessionID:   cs.id,
		Seq:         cs.dlSeq,
		TimestampUS: timestampUS,
		Payload:     pcm,
	}
	cs.dlSeq++
	cs.dlRMS = pcm16RMS(pcm)

	if err := cs.transmitAudioLocked(pkt); err != nil {
		return err
	}

	if cs.dlFEC != nil {
		if fecPkt := cs.dlFEC.AddPacket(pkt); fecPkt != nil {
			if err := cs.transmitAudioLocked(fecPkt); err != nil {
				return err
			}
		}
	}
	return nil
}

func (cs *clientSession) transmitAudioLocked(pkt *protocol.AudioPacket) error {
	cs.infoMu.RLock()
	mode := cs.info.Transport
	peer := cs.peer
	cs.infoMu.RUnlock()

	if isReliableStreamTransport(mode) {
		return cs.sw.WriteAudio(pkt)
	}
	if peer == nil {
		return ErrUDPPeerNotReady
	}
	n, err := pkt.EncodeTo(cs.dlUDPBuf)
	if err != nil {
		return err
	}
	_, err = cs.server.udpConn.WriteToUDP(cs.dlUDPBuf[:n], peer)
	return err
}

func (cs *clientSession) pingLoop() {
	ticker := time.NewTicker(cs.server.cfg.PingInterval)
	defer ticker.Stop()
	pongTimeout := cs.server.cfg.PongTimeout
	if pongTimeout <= 0 {
		pongTimeout = defaultPongTimeout
	}
	for {
		select {
		case <-cs.ctx.Done():
			return
		case now := <-ticker.C:
			lastPong := time.Unix(0, cs.lastPongNS.Load())
			if now.Sub(lastPong) > pongTimeout {
				cs.close()
				return
			}
			ts := now.UnixMicro()
			env, err := protocol.NewControlEnvelope(protocol.MsgTypePing, cs.nextCtrlSeq(), ts, protocol.PingPongPayload{
				ClientTsUS: ts,
				ServerTsUS: 0,
			})
			if err == nil {
				if err := cs.sw.WriteControl(env); err != nil {
					cs.close()
					return
				}
			}
		}
	}
}

func (cs *clientSession) statsLoop() {
	ticker := time.NewTicker(cs.server.cfg.StatsInterval)
	defer ticker.Stop()
	for {
		select {
		case <-cs.ctx.Done():
			return
		case now := <-ticker.C:
			stats := cs.computeStats()
			env, err := protocol.NewControlEnvelope(protocol.MsgTypeStats, cs.nextCtrlSeq(), now.UnixMicro(), stats)
			if err == nil {
				if err := cs.sw.WriteControl(env); err != nil {
					cs.close()
					return
				}
			}
			if cs.server.cb.OnStats != nil {
				cs.server.cb.OnStats(cs.snapshot(), &stats)
			}
		}
	}
}

func (cs *clientSession) computeStats() protocol.StatsPayload {
	var ulLossPct float64
	var ulJitterMS float64
	var ulRMS float64

	if cs.ulJB != nil {
		jbStats := cs.ulJB.Stats()
		ulLossPct = jbStats.LossPct
		ulJitterMS = jbStats.JitterMS
		cs.ulMu.Lock()
		ulRMS = cs.ulRMS
		cs.ulMu.Unlock()
	} else {
		cs.ulMu.Lock()
		if cs.ulInitialized {
			expected := int64(int32(cs.ulHighestSeq-cs.ulBaseSeq)) + 1
			if expected > 0 && uint64(expected) > cs.ulReceived {
				ulLossPct = (float64(uint64(expected)-cs.ulReceived) / float64(expected)) * 100.0
			}
		}
		ulJitterMS = cs.ulJitterUS / 1000.0
		ulRMS = cs.ulRMS
		cs.ulMu.Unlock()
	}

	cs.dlMu.Lock()
	dlRMS := cs.dlRMS
	cs.dlMu.Unlock()

	cs.statMu.Lock()
	rttMS := cs.rttMS
	dlLossPct := cs.downlinkLossPct
	if cs.downlinkRMS > 0 {
		dlRMS = cs.downlinkRMS
	}
	cs.statMu.Unlock()

	return protocol.StatsPayload{
		RTTMS:           rttMS,
		UplinkLossPct:   ulLossPct,
		UplinkJitterMS:  ulJitterMS,
		DownlinkLossPct: dlLossPct,
		UplinkRMS:       ulRMS,
		DownlinkRMS:     dlRMS,
	}
}

func generateSessionID() uint32 {
	var b [4]byte
	for {
		if _, err := rand.Read(b[:]); err == nil {
			id := binary.BigEndian.Uint32(b[:])
			if id != 0 {
				return id
			}
		} else {
			id := uint32(time.Now().UnixNano())
			if id != 0 {
				return id
			}
		}
	}
}

// pcm16RMS computes normalized root-mean-square amplitude in [0.0, 1.0] for PCM16LE samples.
func pcm16RMS(pcm []byte) float64 {
	nSamples := len(pcm) / 2
	if nSamples == 0 {
		return 0
	}
	var sumSq float64
	for i := 0; i < nSamples*2; i += 2 {
		s := int16(binary.LittleEndian.Uint16(pcm[i : i+2]))
		norm := float64(s) / 32768.0
		sumSq += norm * norm
	}
	return math.Sqrt(sumSq / float64(nSamples))
}

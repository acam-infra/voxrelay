package protocol

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

const (
	// Default network ports.
	DefaultTCPPort       = 19554
	DefaultUDPPort       = 19555
	DefaultDiscoveryPort = 19556

	// Wire protocol version.
	ProtocolVersion uint8 = 1

	// 4-byte ASCII magic headers (Big-Endian).
	MagicControl uint32 = 0x56585243 // "VXRC"
	MagicAudio   uint32 = 0x56585241 // "VXRA"

	// Header sizes and payload bounds.
	ControlHeaderSize = 8
	AudioHeaderSize   = 24
	MaxControlPayload = 1048576 // 1 MiB
	MaxAudioPayload   = 4096

	// VerFlags bit masks (lower 4 bits of byte 4).
	FlagDownlink  uint8 = 0x01 // 0 = Uplink (MobileMic->PC), 1 = Downlink (PC->MobileSpeaker)
	FlagFEC       uint8 = 0x02 // 1 = XOR FEC parity packet
	FlagCodecOpus uint8 = 0x04 // 0 = PCM16LE, 1 = Opus
	FlagReserved  uint8 = 0x08

	// Direction constants.
	DirectionUplink   uint8 = 0
	DirectionDownlink uint8 = 1

	// Codec constants.
	CodecPCM16LE uint8 = 0
	CodecOpus    uint8 = 1

	// Control message types.
	MsgTypeHello    = "hello"
	MsgTypeHelloAck = "hello_ack"
	MsgTypeControl  = "control"
	MsgTypePing     = "ping"
	MsgTypePong     = "pong"
	MsgTypeStats    = "stats"

	// Transport mode identifiers.
	TransportUDP        = "udp"
	TransportTCP        = "tcp"
	TransportWiFiDirect = "wifi_direct"
	TransportBluetooth  = "bluetooth"

	// Bluetooth Classic RFCOMM SDP service UUID.
	BluetoothServiceUUID = "7a520001-8c3e-4d9a-b1f2-6e4c8a9b0101"

	// Default audio format parameters.
	DefaultSampleRate      = 48000
	DefaultMicChannels     = 1
	DefaultSpeakerChannels = 2
	DefaultFrameMS         = 5
	DefaultFECGroupSize    = 4

	// DefaultTCPWriteTimeout bounds blocking writes on stalled TCP connections.
	DefaultTCPWriteTimeout = 2 * time.Second
)

var (
	ErrInvalidMagic        = errors.New("protocol: invalid frame magic")
	ErrUnsupportedVersion  = errors.New("protocol: unsupported protocol version")
	ErrPayloadTooLarge     = errors.New("protocol: payload exceeds maximum size")
	ErrPacketTooShort      = errors.New("protocol: packet shorter than required length")
	ErrInvalidChannels     = errors.New("protocol: channels must be 1 or 2")
	ErrInvalidControlFrame = errors.New("protocol: invalid control frame")
)

// AudioPacket represents a binary VXRA audio or FEC packet.
type AudioPacket struct {
	Version     uint8
	Flags       uint8
	Channels    uint8
	SessionID   uint32
	Seq         uint32
	TimestampUS uint64
	Payload     []byte
}

// IsDownlink reports whether the packet travels from PC to mobile speaker.
func (p *AudioPacket) IsDownlink() bool {
	return (p.Flags & FlagDownlink) != 0
}

// IsUplink reports whether the packet travels from mobile mic to PC.
func (p *AudioPacket) IsUplink() bool {
	return (p.Flags & FlagDownlink) == 0
}

// IsFEC reports whether the packet carries XOR FEC parity data.
func (p *AudioPacket) IsFEC() bool {
	return (p.Flags & FlagFEC) != 0
}

// IsOpus reports whether the payload is Opus-encoded rather than PCM16LE.
func (p *AudioPacket) IsOpus() bool {
	return (p.Flags & FlagCodecOpus) != 0
}

// WireSize returns the total encoded byte length of the packet.
func (p *AudioPacket) WireSize() int {
	return AudioHeaderSize + len(p.Payload)
}

// Encode serializes the AudioPacket into a newly allocated byte slice.
func (p *AudioPacket) Encode() ([]byte, error) {
	buf := make([]byte, AudioHeaderSize+len(p.Payload))
	n, err := p.EncodeTo(buf)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

// EncodeTo serializes the AudioPacket into dst and returns the number of bytes written.
func (p *AudioPacket) EncodeTo(dst []byte) (int, error) {
	if len(p.Payload) > MaxAudioPayload {
		return 0, fmt.Errorf("%w: %d > %d", ErrPayloadTooLarge, len(p.Payload), MaxAudioPayload)
	}
	if p.Channels != 1 && p.Channels != 2 {
		return 0, fmt.Errorf("%w: got %d", ErrInvalidChannels, p.Channels)
	}
	total := AudioHeaderSize + len(p.Payload)
	if len(dst) < total {
		return 0, fmt.Errorf("%w: destination buffer %d < %d", ErrPacketTooShort, len(dst), total)
	}

	ver := p.Version
	if ver == 0 {
		ver = ProtocolVersion
	}
	if ver != ProtocolVersion {
		return 0, fmt.Errorf("%w: %d", ErrUnsupportedVersion, ver)
	}

	binary.BigEndian.PutUint32(dst[0:4], MagicAudio)
	dst[4] = (ver << 4) | (p.Flags & 0x0F)
	dst[5] = p.Channels
	binary.BigEndian.PutUint16(dst[6:8], uint16(len(p.Payload)))
	binary.BigEndian.PutUint32(dst[8:12], p.SessionID)
	binary.BigEndian.PutUint32(dst[12:16], p.Seq)
	binary.BigEndian.PutUint64(dst[16:24], p.TimestampUS)
	copy(dst[24:total], p.Payload)
	return total, nil
}

// DecodeAudioPacket parses a binary VXRA packet from buf, copying the payload bytes.
func DecodeAudioPacket(buf []byte) (*AudioPacket, error) {
	if len(buf) < AudioHeaderSize {
		return nil, fmt.Errorf("%w: %d < %d", ErrPacketTooShort, len(buf), AudioHeaderSize)
	}
	magic := binary.BigEndian.Uint32(buf[0:4])
	if magic != MagicAudio {
		return nil, fmt.Errorf("%w: got 0x%08X", ErrInvalidMagic, magic)
	}
	return decodeAudioAfterMagic(buf[4:])
}

func decodeAudioAfterMagic(rest []byte) (*AudioPacket, error) {
	if len(rest) < AudioHeaderSize-4 {
		return nil, fmt.Errorf("%w: header too short", ErrPacketTooShort)
	}
	verFlags := rest[0]
	ver := verFlags >> 4
	if ver != ProtocolVersion {
		return nil, fmt.Errorf("%w: %d", ErrUnsupportedVersion, ver)
	}
	flags := verFlags & 0x0F
	channels := rest[1]
	if channels != 1 && channels != 2 {
		return nil, fmt.Errorf("%w: got %d", ErrInvalidChannels, channels)
	}
	payloadLen := int(binary.BigEndian.Uint16(rest[2:4]))
	if payloadLen > MaxAudioPayload {
		return nil, fmt.Errorf("%w: %d > %d", ErrPayloadTooLarge, payloadLen, MaxAudioPayload)
	}
	headerBodyLen := AudioHeaderSize - 4
	if len(rest) < headerBodyLen+payloadLen {
		return nil, fmt.Errorf("%w: have %d, need %d", ErrPacketTooShort, len(rest), headerBodyLen+payloadLen)
	}

	var payload []byte
	if payloadLen > 0 {
		payload = make([]byte, payloadLen)
		copy(payload, rest[headerBodyLen:headerBodyLen+payloadLen])
	}

	return &AudioPacket{
		Version:     ver,
		Flags:       flags,
		Channels:    channels,
		SessionID:   binary.BigEndian.Uint32(rest[4:8]),
		Seq:         binary.BigEndian.Uint32(rest[8:12]),
		TimestampUS: binary.BigEndian.Uint64(rest[12:20]),
		Payload:     payload,
	}, nil
}

// ControlEnvelope is the JSON envelope carried inside VXRC control frames.
type ControlEnvelope struct {
	Type    string          `json:"type"`
	Seq     uint64          `json:"seq"`
	TsUS    int64           `json:"ts_us"`
	Payload json.RawMessage `json:"payload"`
}

// HelloPayload is sent by the client to initiate a session.
type HelloPayload struct {
	DeviceName      string `json:"device_name"`
	ClientVersion   string `json:"client_version"`
	MicEnabled      bool   `json:"mic_enabled"`
	SpeakerEnabled  bool   `json:"speaker_enabled"`
	SampleRate      int    `json:"sample_rate"`
	MicChannels     int    `json:"mic_channels"`
	SpeakerChannels int    `json:"speaker_channels"`
	FrameMS         int    `json:"frame_ms"`
	Transport       string `json:"transport"`
	UDPPort         int    `json:"udp_port"`
}

// HelloAckPayload is returned by the server in response to hello.
type HelloAckPayload struct {
	SessionID       uint32 `json:"session_id"`
	Accepted        bool   `json:"accepted"`
	UDPPort         int    `json:"udp_port"`
	SampleRate      int    `json:"sample_rate"`
	MicChannels     int    `json:"mic_channels"`
	SpeakerChannels int    `json:"speaker_channels"`
	FrameMS         int    `json:"frame_ms"`
	Transport       string `json:"transport"`
	ServerName      string `json:"server_name"`
}

// ControlPayload synchronizes audio enable/mute/gain/volume state.
type ControlPayload struct {
	MicEnabled     bool    `json:"mic_enabled"`
	SpeakerEnabled bool    `json:"speaker_enabled"`
	MicMuted       bool    `json:"mic_muted"`
	SpeakerMuted   bool    `json:"speaker_muted"`
	MicGainDB      float64 `json:"mic_gain_db"`
	SpeakerVolume  float64 `json:"speaker_volume"`
}

// PingPongPayload carries microsecond timestamps for RTT measurement.
type PingPongPayload struct {
	ClientTsUS int64 `json:"client_ts_us"`
	ServerTsUS int64 `json:"server_ts_us"`
}

// StatsPayload carries periodic link quality and audio level telemetry.
type StatsPayload struct {
	RTTMS           float64 `json:"rtt_ms"`
	UplinkLossPct   float64 `json:"uplink_loss_pct"`
	UplinkJitterMS  float64 `json:"uplink_jitter_ms"`
	DownlinkLossPct float64 `json:"downlink_loss_pct"`
	UplinkRMS       float64 `json:"uplink_rms"`
	DownlinkRMS     float64 `json:"downlink_rms"`
}

// NewControlEnvelope marshals payload into a ControlEnvelope.
func NewControlEnvelope(msgType string, seq uint64, tsUS int64, payload any) (*ControlEnvelope, error) {
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("protocol: marshal control payload: %w", err)
		}
		raw = b
	} else {
		raw = json.RawMessage("{}")
	}
	return &ControlEnvelope{
		Type:    msgType,
		Seq:     seq,
		TsUS:    tsUS,
		Payload: raw,
	}, nil
}

// UnmarshalPayload decodes the envelope's JSON payload into dst.
func (e *ControlEnvelope) UnmarshalPayload(dst any) error {
	if len(e.Payload) == 0 {
		return ErrInvalidControlFrame
	}
	return json.Unmarshal(e.Payload, dst)
}

// EncodeControlFrame encodes a ControlEnvelope as a framed VXRC byte slice.
func EncodeControlFrame(env *ControlEnvelope) ([]byte, error) {
	if env == nil || env.Type == "" {
		return nil, ErrInvalidControlFrame
	}
	body, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("protocol: marshal control envelope: %w", err)
	}
	if len(body) > MaxControlPayload {
		return nil, fmt.Errorf("%w: %d > %d", ErrPayloadTooLarge, len(body), MaxControlPayload)
	}
	buf := make([]byte, ControlHeaderSize+len(body))
	binary.BigEndian.PutUint32(buf[0:4], MagicControl)
	binary.BigEndian.PutUint32(buf[4:8], uint32(len(body)))
	copy(buf[8:], body)
	return buf, nil
}

// DecodeControlFrame parses a complete VXRC control frame from buf.
func DecodeControlFrame(buf []byte) (*ControlEnvelope, error) {
	if len(buf) < ControlHeaderSize {
		return nil, fmt.Errorf("%w: %d < %d", ErrPacketTooShort, len(buf), ControlHeaderSize)
	}
	magic := binary.BigEndian.Uint32(buf[0:4])
	if magic != MagicControl {
		return nil, fmt.Errorf("%w: got 0x%08X", ErrInvalidMagic, magic)
	}
	length := binary.BigEndian.Uint32(buf[4:8])
	if length > MaxControlPayload {
		return nil, fmt.Errorf("%w: %d > %d", ErrPayloadTooLarge, length, MaxControlPayload)
	}
	if len(buf) < ControlHeaderSize+int(length) {
		return nil, fmt.Errorf("%w: have %d, need %d", ErrPacketTooShort, len(buf), ControlHeaderSize+int(length))
	}
	var env ControlEnvelope
	if err := json.Unmarshal(buf[8:8+length], &env); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidControlFrame, err)
	}
	if env.Type == "" {
		return nil, fmt.Errorf("%w: missing type", ErrInvalidControlFrame)
	}
	return &env, nil
}

// FrameKind identifies the type of frame decoded from a multiplexed TCP stream.
type FrameKind uint8

const (
	FrameKindControl FrameKind = iota + 1
	FrameKindAudio
)

// StreamFrame is a single frame read from a multiplexed TCP stream.
type StreamFrame struct {
	Kind    FrameKind
	Control *ControlEnvelope
	Audio   *AudioPacket
}

// StreamReader reads multiplexed VXRC control frames and VXRA audio frames from a TCP stream.
type StreamReader struct {
	br *bufio.Reader
}

// NewStreamReader wraps r with a buffered multiplexed frame reader.
func NewStreamReader(r io.Reader) *StreamReader {
	if br, ok := r.(*bufio.Reader); ok {
		return &StreamReader{br: br}
	}
	return &StreamReader{br: bufio.NewReaderSize(r, 16*1024)}
}

// ReadFrame reads the next VXRC control frame or VXRA audio frame from the stream.
func (r *StreamReader) ReadFrame() (*StreamFrame, error) {
	var magicBuf [4]byte
	if _, err := io.ReadFull(r.br, magicBuf[:]); err != nil {
		return nil, err
	}
	magic := binary.BigEndian.Uint32(magicBuf[:])

	switch magic {
	case MagicControl:
		var lenBuf [4]byte
		if _, err := io.ReadFull(r.br, lenBuf[:]); err != nil {
			return nil, err
		}
		length := binary.BigEndian.Uint32(lenBuf[:])
		if length > MaxControlPayload {
			return nil, fmt.Errorf("%w: %d > %d", ErrPayloadTooLarge, length, MaxControlPayload)
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(r.br, body); err != nil {
			return nil, err
		}
		var env ControlEnvelope
		if err := json.Unmarshal(body, &env); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidControlFrame, err)
		}
		if env.Type == "" {
			return nil, fmt.Errorf("%w: missing type", ErrInvalidControlFrame)
		}
		return &StreamFrame{
			Kind:    FrameKindControl,
			Control: &env,
		}, nil

	case MagicAudio:
		var hdrRest [AudioHeaderSize - 4]byte
		if _, err := io.ReadFull(r.br, hdrRest[:]); err != nil {
			return nil, err
		}
		ver := hdrRest[0] >> 4
		if ver != ProtocolVersion {
			return nil, fmt.Errorf("%w: %d", ErrUnsupportedVersion, ver)
		}
		channels := hdrRest[1]
		if channels != 1 && channels != 2 {
			return nil, fmt.Errorf("%w: got %d", ErrInvalidChannels, channels)
		}
		payloadLen := int(binary.BigEndian.Uint16(hdrRest[2:4]))
		if payloadLen > MaxAudioPayload {
			return nil, fmt.Errorf("%w: %d > %d", ErrPayloadTooLarge, payloadLen, MaxAudioPayload)
		}
		var payload []byte
		if payloadLen > 0 {
			payload = make([]byte, payloadLen)
			if _, err := io.ReadFull(r.br, payload); err != nil {
				return nil, err
			}
		}
		pkt := &AudioPacket{
			Version:     ver,
			Flags:       hdrRest[0] & 0x0F,
			Channels:    channels,
			SessionID:   binary.BigEndian.Uint32(hdrRest[4:8]),
			Seq:         binary.BigEndian.Uint32(hdrRest[8:12]),
			TimestampUS: binary.BigEndian.Uint64(hdrRest[12:20]),
			Payload:     payload,
		}
		return &StreamFrame{
			Kind:  FrameKindAudio,
			Audio: pkt,
		}, nil

	default:
		return nil, fmt.Errorf("%w: got 0x%08X", ErrInvalidMagic, magic)
	}
}

type writeDeadliner interface {
	SetWriteDeadline(time.Time) error
}

// StreamWriter writes multiplexed VXRC control frames and VXRA audio frames safely from multiple goroutines.
type StreamWriter struct {
	mu           sync.Mutex
	w            io.Writer
	audioBuf     []byte
	writeTimeout time.Duration
}

// NewStreamWriter creates a synchronized multiplexed frame writer over w.
// When w supports SetWriteDeadline (such as net.Conn), a default 2s write deadline
// is applied to every frame write so stalled peers cannot hang callers indefinitely.
func NewStreamWriter(w io.Writer) *StreamWriter {
	return &StreamWriter{
		w:            w,
		audioBuf:     make([]byte, AudioHeaderSize+MaxAudioPayload),
		writeTimeout: DefaultTCPWriteTimeout,
	}
}

// SetWriteTimeout overrides the per-write deadline applied to connections supporting SetWriteDeadline.
// A non-positive duration disables write deadlines.
func (w *StreamWriter) SetWriteTimeout(d time.Duration) {
	w.mu.Lock()
	w.writeTimeout = d
	w.mu.Unlock()
}

func (w *StreamWriter) applyWriteDeadlineLocked() {
	if w.writeTimeout <= 0 {
		return
	}
	if wd, ok := w.w.(writeDeadliner); ok {
		_ = wd.SetWriteDeadline(time.Now().Add(w.writeTimeout))
	}
}

// WriteControl encodes and writes a VXRC control frame.
func (w *StreamWriter) WriteControl(env *ControlEnvelope) error {
	frame, err := EncodeControlFrame(env)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.applyWriteDeadlineLocked()
	return writeAll(w.w, frame)
}

// WriteAudio encodes and writes a VXRA audio or FEC frame.
func (w *StreamWriter) WriteAudio(pkt *AudioPacket) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := pkt.EncodeTo(w.audioBuf)
	if err != nil {
		return err
	}
	w.applyWriteDeadlineLocked()
	return writeAll(w.w, w.audioBuf[:n])
}

func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

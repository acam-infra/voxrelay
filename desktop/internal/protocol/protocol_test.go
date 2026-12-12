package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"testing"
	"time"
)

func TestAudioPacketRoundTripAndWireFormat(t *testing.T) {
	payload := make([]byte, 480) // 5ms @ 48kHz mono PCM16LE
	for i := range payload {
		payload[i] = byte(i * 7)
	}

	orig := &AudioPacket{
		Version:     ProtocolVersion,
		Flags:       FlagDownlink | FlagCodecOpus,
		Channels:    2,
		SessionID:   0x12345678,
		Seq:         42,
		TimestampUS: 1734000000123456,
		Payload:     payload,
	}

	wire, err := orig.Encode()
	if err != nil {
		t.Fatalf("Encode failed: %v", err)
	}
	if len(wire) != AudioHeaderSize+len(payload) {
		t.Fatalf("unexpected wire length: got %d want %d", len(wire), AudioHeaderSize+len(payload))
	}

	// Verify exact big-endian byte layout per WIRE PROTOCOL v1 contract.
	if string(wire[0:4]) != "VXRA" {
		t.Fatalf("magic mismatch: got %q", string(wire[0:4]))
	}
	if wire[4] != byte((ProtocolVersion<<4)|(FlagDownlink|FlagCodecOpus)) {
		t.Fatalf("VerFlags mismatch: got 0x%02X", wire[4])
	}
	if wire[5] != 2 {
		t.Fatalf("Channels mismatch: got %d", wire[5])
	}
	if binary.BigEndian.Uint16(wire[6:8]) != 480 {
		t.Fatalf("PayloadLen mismatch: got %d", binary.BigEndian.Uint16(wire[6:8]))
	}
	if binary.BigEndian.Uint32(wire[8:12]) != 0x12345678 {
		t.Fatalf("SessionID mismatch")
	}
	if binary.BigEndian.Uint32(wire[12:16]) != 42 {
		t.Fatalf("Seq mismatch")
	}
	if binary.BigEndian.Uint64(wire[16:24]) != 1734000000123456 {
		t.Fatalf("TimestampUS mismatch")
	}

	decoded, err := DecodeAudioPacket(wire)
	if err != nil {
		t.Fatalf("DecodeAudioPacket failed: %v", err)
	}
	if decoded.Version != ProtocolVersion || decoded.Flags != orig.Flags || decoded.Channels != orig.Channels ||
		decoded.SessionID != orig.SessionID || decoded.Seq != orig.Seq || decoded.TimestampUS != orig.TimestampUS {
		t.Fatalf("decoded header mismatch: got %+v want %+v", decoded, orig)
	}
	if !bytes.Equal(decoded.Payload, orig.Payload) {
		t.Fatalf("decoded payload mismatch")
	}
	if !decoded.IsDownlink() || decoded.IsUplink() || decoded.IsFEC() || !decoded.IsOpus() {
		t.Fatalf("flag helper mismatch")
	}
}

func TestAudioPacketValidationErrors(t *testing.T) {
	if _, err := DecodeAudioPacket([]byte("short")); !errors.Is(err, ErrPacketTooShort) {
		t.Fatalf("expected ErrPacketTooShort, got %v", err)
	}

	badMagic := make([]byte, AudioHeaderSize)
	copy(badMagic[0:4], "XXXX")
	if _, err := DecodeAudioPacket(badMagic); !errors.Is(err, ErrInvalidMagic) {
		t.Fatalf("expected ErrInvalidMagic, got %v", err)
	}

	oversize := &AudioPacket{Channels: 1, Payload: make([]byte, MaxAudioPayload+1)}
	if _, err := oversize.Encode(); !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("expected ErrPayloadTooLarge, got %v", err)
	}

	badCh := &AudioPacket{Channels: 3, Payload: []byte{1, 2}}
	if _, err := badCh.Encode(); !errors.Is(err, ErrInvalidChannels) {
		t.Fatalf("expected ErrInvalidChannels, got %v", err)
	}
}

func TestControlFrameRoundTrip(t *testing.T) {
	hello := HelloPayload{
		DeviceName:      "Pixel 9",
		ClientVersion:   "0.1.0",
		MicEnabled:      true,
		SpeakerEnabled:  true,
		SampleRate:      48000,
		MicChannels:     1,
		SpeakerChannels: 2,
		FrameMS:         5,
		Transport:       TransportUDP,
		UDPPort:         DefaultUDPPort,
	}
	env, err := NewControlEnvelope(MsgTypeHello, 1, 123456789, hello)
	if err != nil {
		t.Fatalf("NewControlEnvelope failed: %v", err)
	}

	frame, err := EncodeControlFrame(env)
	if err != nil {
		t.Fatalf("EncodeControlFrame failed: %v", err)
	}
	if string(frame[0:4]) != "VXRC" {
		t.Fatalf("expected VXRC magic, got %q", string(frame[0:4]))
	}
	length := binary.BigEndian.Uint32(frame[4:8])
	if int(length) != len(frame)-ControlHeaderSize {
		t.Fatalf("length header mismatch: %d != %d", length, len(frame)-ControlHeaderSize)
	}

	gotEnv, err := DecodeControlFrame(frame)
	if err != nil {
		t.Fatalf("DecodeControlFrame failed: %v", err)
	}
	if gotEnv.Type != MsgTypeHello || gotEnv.Seq != 1 || gotEnv.TsUS != 123456789 {
		t.Fatalf("envelope mismatch: %+v", gotEnv)
	}
	var gotHello HelloPayload
	if err := gotEnv.UnmarshalPayload(&gotHello); err != nil {
		t.Fatalf("UnmarshalPayload failed: %v", err)
	}
	if gotHello != hello {
		t.Fatalf("hello payload mismatch: got %+v want %+v", gotHello, hello)
	}
}

func TestTCPStreamMultiplexing(t *testing.T) {
	var buf bytes.Buffer
	sw := NewStreamWriter(&buf)

	ctrlEnv, err := NewControlEnvelope(MsgTypePing, 7, 9999, PingPongPayload{ClientTsUS: 9999})
	if err != nil {
		t.Fatalf("NewControlEnvelope failed: %v", err)
	}
	audioPkt := &AudioPacket{
		Version:     ProtocolVersion,
		Flags:       0,
		Channels:    1,
		SessionID:   777,
		Seq:         100,
		TimestampUS: 500000,
		Payload:     []byte{10, 20, 30, 40, 50, 60},
	}
	ctrlEnv2, err := NewControlEnvelope(MsgTypeControl, 8, 10000, ControlPayload{
		MicEnabled:     true,
		SpeakerEnabled: true,
		MicGainDB:      3.5,
		SpeakerVolume:  0.85,
	})
	if err != nil {
		t.Fatalf("NewControlEnvelope 2 failed: %v", err)
	}

	if err := sw.WriteControl(ctrlEnv); err != nil {
		t.Fatalf("WriteControl 1 failed: %v", err)
	}
	if err := sw.WriteAudio(audioPkt); err != nil {
		t.Fatalf("WriteAudio failed: %v", err)
	}
	if err := sw.WriteControl(ctrlEnv2); err != nil {
		t.Fatalf("WriteControl 2 failed: %v", err)
	}

	sr := NewStreamReader(&buf)

	f1, err := sr.ReadFrame()
	if err != nil || f1.Kind != FrameKindControl || f1.Control.Type != MsgTypePing || f1.Control.Seq != 7 {
		t.Fatalf("frame 1 mismatch: frame=%+v err=%v", f1, err)
	}
	f2, err := sr.ReadFrame()
	if err != nil || f2.Kind != FrameKindAudio || f2.Audio.Seq != 100 || !bytes.Equal(f2.Audio.Payload, audioPkt.Payload) {
		t.Fatalf("frame 2 mismatch: frame=%+v err=%v", f2, err)
	}
	f3, err := sr.ReadFrame()
	if err != nil || f3.Kind != FrameKindControl || f3.Control.Type != MsgTypeControl || f3.Control.Seq != 8 {
		t.Fatalf("frame 3 mismatch: frame=%+v err=%v", f3, err)
	}
}

func TestStreamWriterWriteDeadline(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	sw := NewStreamWriter(c1)
	sw.SetWriteTimeout(50 * time.Millisecond)

	env, err := NewControlEnvelope(MsgTypePing, 1, 123, PingPongPayload{ClientTsUS: 123})
	if err != nil {
		t.Fatalf("NewControlEnvelope failed: %v", err)
	}
	// Nobody reads from c2, so WriteControl must fail with a timeout rather than hanging.
	err = sw.WriteControl(env)
	if err == nil {
		t.Fatalf("expected timeout error on stalled pipe")
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("expected net timeout error, got %v", err)
	}
}

func TestXORFECSingleLossRecovery(t *testing.T) {
	if DefaultFECGroupSize != 4 {
		t.Fatalf("expected DefaultFECGroupSize=4, got %d", DefaultFECGroupSize)
	}

	enc := NewFECEncoder(DefaultFECGroupSize)
	packets := make([]*AudioPacket, DefaultFECGroupSize)

	var fecPkt *AudioPacket
	for i := 0; i < DefaultFECGroupSize; i++ {
		// Variable lengths to verify original length table restoration.
		pLen := 480 - (i%3)*10
		data := make([]byte, pLen)
		for j := range data {
			data[j] = byte((i*31 + j*13) & 0xFF)
		}
		packets[i] = &AudioPacket{
			Version:     ProtocolVersion,
			Flags:       FlagDownlink,
			Channels:    1,
			SessionID:   999,
			Seq:         uint32(1000 + i),
			TimestampUS: uint64(5000 * (i + 1)),
			Payload:     data,
		}
		out := enc.AddPacket(packets[i])
		if i < DefaultFECGroupSize-1 && out != nil {
			t.Fatalf("unexpected early FEC packet at index %d", i)
		}
		if i == DefaultFECGroupSize-1 {
			fecPkt = out
		}
	}

	if fecPkt == nil {
		t.Fatalf("expected FEC packet after %d data packets", DefaultFECGroupSize)
	}
	if !fecPkt.IsFEC() || !fecPkt.IsDownlink() || fecPkt.Seq != 1000 {
		t.Fatalf("unexpected FEC header: %+v", fecPkt)
	}

	// Test dropping every possible single index in the 4-packet group.
	for dropIdx := 0; dropIdx < DefaultFECGroupSize; dropIdx++ {
		dec := NewFECDecoder()
		for i := 0; i < DefaultFECGroupSize; i++ {
			if i == dropIdx {
				continue
			}
			if rec := dec.AddData(packets[i]); len(rec) != 0 {
				t.Fatalf("unexpected recovery before FEC arrived")
			}
		}
		rec, err := dec.AddFEC(fecPkt)
		if err != nil {
			t.Fatalf("AddFEC failed for dropIdx %d: %v", dropIdx, err)
		}
		if len(rec) != 1 {
			t.Fatalf("dropIdx %d: expected 1 recovered packet, got %d", dropIdx, len(rec))
		}
		if rec[0].Seq != packets[dropIdx].Seq {
			t.Fatalf("dropIdx %d: recovered seq %d != want %d", dropIdx, rec[0].Seq, packets[dropIdx].Seq)
		}
		if !bytes.Equal(rec[0].Payload, packets[dropIdx].Payload) {
			t.Fatalf("dropIdx %d: recovered payload mismatch (got len %d, want %d)",
				dropIdx, len(rec[0].Payload), len(packets[dropIdx].Payload))
		}
		if rec[0].IsFEC() || !rec[0].IsDownlink() {
			t.Fatalf("dropIdx %d: recovered flags wrong: 0x%02X", dropIdx, rec[0].Flags)
		}
	}

	// Test out-of-order: FEC arrives before the final data packet, while packet #1 is missing.
	const missingIdx = 1
	dec := NewFECDecoder()
	for i := 0; i < DefaultFECGroupSize-1; i++ {
		if i == missingIdx {
			continue
		}
		dec.AddData(packets[i])
	}
	rec1, err := dec.AddFEC(fecPkt)
	if err != nil || len(rec1) != 0 {
		t.Fatalf("expected 0 recovered with 2 missing packets, got %d err=%v", len(rec1), err)
	}
	rec2 := dec.AddData(packets[DefaultFECGroupSize-1])
	if len(rec2) != 1 || rec2[0].Seq != packets[missingIdx].Seq || !bytes.Equal(rec2[0].Payload, packets[missingIdx].Payload) {
		t.Fatalf("expected recovery of packet %d when final packet arrived, got %+v", missingIdx, rec2)
	}
}

func TestFECDecoderGroupOrderCleanup(t *testing.T) {
	enc := NewFECEncoder(DefaultFECGroupSize)
	dec := NewFECDecoder()

	// Process 40 complete 4+1 groups (exceeding maxGroups=32) and verify groupOrder stays empty.
	for g := 0; g < 40; g++ {
		baseSeq := uint32(g * DefaultFECGroupSize)
		var fecPkt *AudioPacket
		for i := 0; i < DefaultFECGroupSize; i++ {
			pkt := &AudioPacket{
				Version:     ProtocolVersion,
				Channels:    1,
				SessionID:   1,
				Seq:         baseSeq + uint32(i),
				TimestampUS: uint64(baseSeq+uint32(i)) * 5000,
				Payload:     []byte{byte(g), byte(i), 0xAA, 0x55},
			}
			dec.AddData(pkt)
			if f := enc.AddPacket(pkt); f != nil {
				fecPkt = f
			}
		}
		if _, err := dec.AddFEC(fecPkt); err != nil {
			t.Fatalf("group %d AddFEC failed: %v", g, err)
		}
	}

	if len(dec.groups) != 0 || len(dec.groupOrder) != 0 {
		t.Fatalf("expected 0 active groups and 0 groupOrder entries, got groups=%d groupOrder=%d",
			len(dec.groups), len(dec.groupOrder))
	}
}

func TestJitterBufferReorderingFECLossAndAdaptation(t *testing.T) {
	cfg := DefaultJitterConfig()
	cfg.InitialDelay = 25 * time.Millisecond // 5 frames @ 5ms (fits 4+1 FEC 20ms span)
	jb := NewJitterBuffer(cfg)

	enc := NewFECEncoder(DefaultFECGroupSize)
	baseTime := time.Unix(1700000000, 0)

	makePkt := func(seq uint32) *AudioPacket {
		return &AudioPacket{
			Version:     ProtocolVersion,
			Channels:    1,
			SessionID:   1,
			Seq:         seq,
			TimestampUS: uint64(seq) * 5000,
			Payload:     []byte{byte(seq), byte(seq + 1), byte(seq + 2), byte(seq + 3)},
		}
	}

	// Generate 8 packets across two 4+1 FEC groups.
	pkts := make([]*AudioPacket, 8)
	var fecPkts []*AudioPacket
	for i := 0; i < 8; i++ {
		pkts[i] = makePkt(uint32(i))
		if f := enc.AddPacket(pkts[i]); f != nil {
			fecPkts = append(fecPkts, f)
		}
	}
	if len(fecPkts) != 2 {
		t.Fatalf("expected 2 FEC packets for 8 data packets, got %d", len(fecPkts))
	}

	// Push group 0 (0..3) out-of-order with packet 1 dropped, then group 0 FEC.
	// Push group 1 (4..7) with packet 6 dropped, then group 1 FEC.
	order := []int{0, 3, 2}
	for idx, seqIdx := range order {
		jitterOffset := time.Duration((idx%3)*2) * time.Millisecond
		jb.PushAt(pkts[seqIdx], baseTime.Add(time.Duration(seqIdx)*5*time.Millisecond+jitterOffset))
	}
	jb.PushAt(fecPkts[0], baseTime.Add(21*time.Millisecond))

	for _, seqIdx := range []int{4, 5, 7} {
		jb.PushAt(pkts[seqIdx], baseTime.Add(time.Duration(seqIdx)*5*time.Millisecond))
	}
	jb.PushAt(fecPkts[1], baseTime.Add(41*time.Millisecond))

	// Pop all 8 packets in strict sequence order 0..7.
	for wantSeq := uint32(0); wantSeq < 8; wantSeq++ {
		got, ok := jb.Pop()
		if !ok {
			t.Fatalf("expected packet %d, got nil", wantSeq)
		}
		if got.Seq != wantSeq {
			t.Fatalf("out-of-order pop: got seq %d, want %d", got.Seq, wantSeq)
		}
		if !bytes.Equal(got.Payload, pkts[wantSeq].Payload) {
			t.Fatalf("payload mismatch at seq %d", wantSeq)
		}
	}

	// Push a stale packet (seq 2) and verify it is dropped as late.
	jb.PushAt(pkts[2], baseTime.Add(100*time.Millisecond))

	// Push packets 8, 10, 11, 12 (dropping 9 without FEC) and pop to verify loss counting.
	for _, seq := range []uint32{8, 10, 11, 12} {
		jb.PushAt(makePkt(seq), baseTime.Add(time.Duration(seq)*5*time.Millisecond))
	}
	p8, ok := jb.Pop()
	if !ok || p8.Seq != 8 {
		t.Fatalf("expected seq 8, got %+v ok=%v", p8, ok)
	}
	// Slot 9 is missing -> Pop returns (nil, false) and records loss.
	if p9, ok := jb.Pop(); ok || p9 != nil {
		t.Fatalf("expected concealed slot for missing seq 9, got %+v", p9)
	}
	p10, ok := jb.Pop()
	if !ok || p10.Seq != 10 {
		t.Fatalf("expected seq 10 after missing 9, got %+v ok=%v", p10, ok)
	}

	stats := jb.Stats()
	if stats.FECRecovered != 2 {
		t.Fatalf("expected 2 FEC recoveries, got %d", stats.FECRecovered)
	}
	if stats.LateDropped != 1 {
		t.Fatalf("expected 1 late dropped packet, got %d", stats.LateDropped)
	}
	if stats.Lost < 1 || stats.LossPct <= 0 {
		t.Fatalf("expected non-zero loss metrics, got %+v", stats)
	}
	if stats.TargetDelayMS < 20 || stats.TargetDelayMS > 60 {
		t.Fatalf("target delay out of [20, 60]ms bounds: %.2fms", stats.TargetDelayMS)
	}
}

func TestJitterBufferNTPClockStepClamp(t *testing.T) {
	jb := NewJitterBuffer(DefaultJitterConfig())
	baseTime := time.Unix(1700000000, 0)

	makePkt := func(seq uint32) *AudioPacket {
		return &AudioPacket{
			Version:     ProtocolVersion,
			Channels:    1,
			SessionID:   1,
			Seq:         seq,
			TimestampUS: uint64(seq) * 5000,
			Payload:     []byte{1, 2, 3, 4},
		}
	}

	jb.PushAt(makePkt(0), baseTime)
	// Simulate a huge +10s NTP wall-clock jump on packet 1.
	jb.PushAt(makePkt(1), baseTime.Add(10*time.Second+5*time.Millisecond))
	// Simulate a huge -10s NTP wall-clock jump on packet 2.
	jb.PushAt(makePkt(2), baseTime.Add(10*time.Millisecond))

	stats := jb.Stats()
	// With +/-500ms clamp, two max steps yield at most ~60.6ms jitter (well under 100ms),
	// whereas unclamped 10s steps would exceed 1,200ms.
	if stats.JitterMS > 100.0 {
		t.Fatalf("expected NTP clock step jitter to be clamped below 100ms, got %.2fms", stats.JitterMS)
	}
}

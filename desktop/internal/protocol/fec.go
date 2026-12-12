package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
)

var (
	ErrInvalidFECPayload = errors.New("protocol: invalid FEC payload")
)

// FECPayload is the decoded wire payload of an XOR FEC parity packet:
// [1B groupSize][groupSize*2B original lengths uint16 BE][maxLen B XOR parity bytes].
type FECPayload struct {
	GroupSize uint8
	Lengths   []uint16
	Parity    []byte
}

// EncodeFECPayload serializes an XOR FEC payload into the wire format.
func EncodeFECPayload(groupSize uint8, lengths []uint16, parity []byte) ([]byte, error) {
	if groupSize == 0 || int(groupSize) != len(lengths) {
		return nil, fmt.Errorf("%w: groupSize=%d lengths=%d", ErrInvalidFECPayload, groupSize, len(lengths))
	}
	total := 1 + int(groupSize)*2 + len(parity)
	if total > MaxAudioPayload {
		return nil, fmt.Errorf("%w: FEC payload %d > %d", ErrPayloadTooLarge, total, MaxAudioPayload)
	}
	out := make([]byte, total)
	out[0] = groupSize
	off := 1
	for _, l := range lengths {
		binary.BigEndian.PutUint16(out[off:off+2], l)
		off += 2
	}
	copy(out[off:], parity)
	return out, nil
}

// DecodeFECPayload parses an XOR FEC payload from raw bytes.
func DecodeFECPayload(data []byte) (*FECPayload, error) {
	if len(data) < 1 {
		return nil, fmt.Errorf("%w: empty payload", ErrInvalidFECPayload)
	}
	groupSize := data[0]
	if groupSize == 0 {
		return nil, fmt.Errorf("%w: zero groupSize", ErrInvalidFECPayload)
	}
	headerLen := 1 + int(groupSize)*2
	if len(data) < headerLen {
		return nil, fmt.Errorf("%w: payload %d < %d", ErrInvalidFECPayload, len(data), headerLen)
	}
	lengths := make([]uint16, groupSize)
	off := 1
	maxLen := 0
	for i := 0; i < int(groupSize); i++ {
		l := binary.BigEndian.Uint16(data[off : off+2])
		lengths[i] = l
		if int(l) > maxLen {
			maxLen = int(l)
		}
		off += 2
	}
	parity := make([]byte, len(data)-headerLen)
	copy(parity, data[headerLen:])
	if len(parity) < maxLen {
		return nil, fmt.Errorf("%w: parity %d < maxLen %d", ErrInvalidFECPayload, len(parity), maxLen)
	}
	return &FECPayload{
		GroupSize: groupSize,
		Lengths:   lengths,
		Parity:    parity,
	}, nil
}

// FECEncoder generates 1 XOR parity packet for every groupSize consecutive audio packets.
type FECEncoder struct {
	groupSize int
	startSeq  uint32
	nextSeq   uint32
	count     int
	sessionID uint32
	channels  uint8
	flags     uint8
	lengths   []uint16
	parity    []byte
	maxLen    int
}

// NewFECEncoder creates a new XOR FEC encoder with the given group size (defaults to DefaultFECGroupSize = 4).
func NewFECEncoder(groupSize int) *FECEncoder {
	if groupSize <= 0 || groupSize > 255 {
		groupSize = DefaultFECGroupSize
	}
	return &FECEncoder{
		groupSize: groupSize,
		lengths:   make([]uint16, 0, groupSize),
	}
}

// GroupSize returns the configured FEC group size.
func (e *FECEncoder) GroupSize() int {
	return e.groupSize
}

// Reset clears any partially accumulated FEC group.
func (e *FECEncoder) Reset() {
	e.count = 0
	e.lengths = e.lengths[:0]
	e.parity = e.parity[:0]
	e.maxLen = 0
}

// AddPacket feeds a data AudioPacket into the encoder.
// When groupSize consecutive packets have been accumulated, it returns the corresponding
// XOR FEC AudioPacket (with Seq = groupStartSeq and FlagFEC set) and resets the group.
// Otherwise it returns nil.
func (e *FECEncoder) AddPacket(pkt *AudioPacket) *AudioPacket {
	if pkt == nil || pkt.IsFEC() {
		return nil
	}

	baseFlags := pkt.Flags &^ FlagFEC
	if e.count > 0 && (pkt.Seq != e.nextSeq || pkt.SessionID != e.sessionID || pkt.Channels != e.channels || baseFlags != e.flags) {
		e.Reset()
	}

	if e.count == 0 {
		e.startSeq = pkt.Seq
		e.sessionID = pkt.SessionID
		e.channels = pkt.Channels
		e.flags = baseFlags
	}

	pLen := len(pkt.Payload)
	if pLen > e.maxLen {
		if cap(e.parity) >= pLen {
			oldLen := len(e.parity)
			e.parity = e.parity[:pLen]
			for i := oldLen; i < pLen; i++ {
				e.parity[i] = 0
			}
		} else {
			grown := make([]byte, pLen)
			copy(grown, e.parity)
			e.parity = grown
		}
		e.maxLen = pLen
	}
	for i := 0; i < pLen; i++ {
		e.parity[i] ^= pkt.Payload[i]
	}

	e.lengths = append(e.lengths, uint16(pLen))
	e.count++
	e.nextSeq = pkt.Seq + 1

	if e.count < e.groupSize {
		return nil
	}

	fecBody, err := EncodeFECPayload(uint8(e.groupSize), e.lengths, e.parity[:e.maxLen])
	startSeq := e.startSeq
	sessionID := e.sessionID
	channels := e.channels
	flags := e.flags | FlagFEC
	tsUS := pkt.TimestampUS
	e.Reset()
	if err != nil {
		return nil
	}

	return &AudioPacket{
		Version:     ProtocolVersion,
		Flags:       flags,
		Channels:    channels,
		SessionID:   sessionID,
		Seq:         startSeq,
		TimestampUS: tsUS,
		Payload:     fecBody,
	}
}

type fecGroupEntry struct {
	startSeq    uint32
	sessionID   uint32
	channels    uint8
	flags       uint8
	timestampUS uint64
	payload     *FECPayload
}

// FECDecoder buffers recent data and FEC parity packets to recover single-packet losses per group.
type FECDecoder struct {
	maxDataPackets int
	maxGroups      int

	dataPackets map[uint32]*AudioPacket
	dataOrder   []uint32

	groups     map[uint32]*fecGroupEntry
	groupOrder []uint32

	recoveredCount uint64
}

// NewFECDecoder creates a bounded XOR FEC decoder.
func NewFECDecoder() *FECDecoder {
	return &FECDecoder{
		maxDataPackets: 256,
		maxGroups:      32,
		dataPackets:    make(map[uint32]*AudioPacket, 256),
		dataOrder:      make([]uint32, 0, 256),
		groups:         make(map[uint32]*fecGroupEntry, 32),
		groupOrder:     make([]uint32, 0, 32),
	}
}

// Reset clears all buffered data and parity packets.
func (d *FECDecoder) Reset() {
	clear(d.dataPackets)
	d.dataOrder = d.dataOrder[:0]
	clear(d.groups)
	d.groupOrder = d.groupOrder[:0]
}

// RecoveredCount returns the total number of packets recovered via XOR FEC.
func (d *FECDecoder) RecoveredCount() uint64 {
	return d.recoveredCount
}

// AddData registers a received audio data packet and returns any packets recovered from pending FEC groups.
func (d *FECDecoder) AddData(pkt *AudioPacket) []*AudioPacket {
	if pkt == nil || pkt.IsFEC() {
		return nil
	}
	d.storeData(pkt)
	return d.tryRecoverAll()
}

// AddFEC registers a received XOR FEC parity packet and returns any packet immediately recovered.
func (d *FECDecoder) AddFEC(fecPkt *AudioPacket) ([]*AudioPacket, error) {
	if fecPkt == nil || !fecPkt.IsFEC() {
		return nil, ErrInvalidFECPayload
	}
	fp, err := DecodeFECPayload(fecPkt.Payload)
	if err != nil {
		return nil, err
	}
	entry := &fecGroupEntry{
		startSeq:    fecPkt.Seq,
		sessionID:   fecPkt.SessionID,
		channels:    fecPkt.Channels,
		flags:       fecPkt.Flags &^ FlagFEC,
		timestampUS: fecPkt.TimestampUS,
		payload:     fp,
	}
	if _, exists := d.groups[entry.startSeq]; !exists {
		d.groupOrder = append(d.groupOrder, entry.startSeq)
	}
	d.groups[entry.startSeq] = entry
	d.pruneGroups()

	return d.tryRecoverAll(), nil
}

func (d *FECDecoder) storeData(pkt *AudioPacket) {
	if _, exists := d.dataPackets[pkt.Seq]; exists {
		return
	}
	cp := *pkt
	if len(pkt.Payload) > 0 {
		cp.Payload = make([]byte, len(pkt.Payload))
		copy(cp.Payload, pkt.Payload)
	}
	d.dataPackets[pkt.Seq] = &cp
	d.dataOrder = append(d.dataOrder, pkt.Seq)
	for len(d.dataOrder) > d.maxDataPackets {
		oldest := d.dataOrder[0]
		d.dataOrder = d.dataOrder[1:]
		delete(d.dataPackets, oldest)
	}
}

func (d *FECDecoder) removeGroup(startSeq uint32) {
	delete(d.groups, startSeq)
	for i, seq := range d.groupOrder {
		if seq == startSeq {
			d.groupOrder = append(d.groupOrder[:i], d.groupOrder[i+1:]...)
			break
		}
	}
}

func (d *FECDecoder) pruneGroups() {
	for len(d.groupOrder) > d.maxGroups {
		oldest := d.groupOrder[0]
		d.groupOrder = d.groupOrder[1:]
		delete(d.groups, oldest)
	}
}

func (d *FECDecoder) tryRecoverAll() []*AudioPacket {
	var recovered []*AudioPacket
	for startSeq, g := range d.groups {
		groupSize := int(g.payload.GroupSize)
		missingIdx := -1
		missingCount := 0

		for i := 0; i < groupSize; i++ {
			seq := startSeq + uint32(i)
			if _, ok := d.dataPackets[seq]; !ok {
				missingIdx = i
				missingCount++
				if missingCount > 1 {
					break
				}
			}
		}

		if missingCount == 0 {
			d.removeGroup(startSeq)
			continue
		}
		if missingCount > 1 {
			continue
		}

		// Exactly 1 packet is missing: recover via XOR.
		recBuf := make([]byte, len(g.payload.Parity))
		copy(recBuf, g.payload.Parity)
		for i := 0; i < groupSize; i++ {
			if i == missingIdx {
				continue
			}
			p := d.dataPackets[startSeq+uint32(i)]
			for b := 0; b < len(p.Payload) && b < len(recBuf); b++ {
				recBuf[b] ^= p.Payload[b]
			}
		}

		targetLen := int(g.payload.Lengths[missingIdx])
		if targetLen > len(recBuf) {
			d.removeGroup(startSeq)
			continue
		}
		recPayload := make([]byte, targetLen)
		copy(recPayload, recBuf[:targetLen])

		recSeq := startSeq + uint32(missingIdx)
		recTS := d.estimateTimestamp(startSeq, groupSize, missingIdx, g.timestampUS)
		recPkt := &AudioPacket{
			Version:     ProtocolVersion,
			Flags:       g.flags,
			Channels:    g.channels,
			SessionID:   g.sessionID,
			Seq:         recSeq,
			TimestampUS: recTS,
			Payload:     recPayload,
		}

		d.storeData(recPkt)
		d.recoveredCount++
		d.removeGroup(startSeq)
		recovered = append(recovered, recPkt)
	}
	return recovered
}

func (d *FECDecoder) estimateTimestamp(startSeq uint32, groupSize, missingIdx int, fallback uint64) uint64 {
	// Interpolate from immediate neighbors when available.
	if missingIdx > 0 && missingIdx+1 < groupSize {
		prev, okPrev := d.dataPackets[startSeq+uint32(missingIdx-1)]
		next, okNext := d.dataPackets[startSeq+uint32(missingIdx+1)]
		if okPrev && okNext && next.TimestampUS >= prev.TimestampUS {
			return prev.TimestampUS + (next.TimestampUS-prev.TimestampUS)/2
		}
	}
	if missingIdx > 0 {
		if prev, ok := d.dataPackets[startSeq+uint32(missingIdx-1)]; ok {
			return prev.TimestampUS + uint64(DefaultFrameMS*1000)
		}
	}
	if missingIdx+1 < groupSize {
		if next, ok := d.dataPackets[startSeq+uint32(missingIdx+1)]; ok && next.TimestampUS >= uint64(DefaultFrameMS*1000) {
			return next.TimestampUS - uint64(DefaultFrameMS*1000)
		}
	}
	return fallback
}

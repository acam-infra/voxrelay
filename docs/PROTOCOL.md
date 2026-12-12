# VoxRelay Wire Protocol Specification (v1)

VoxRelay is a low-latency, full-duplex audio bridge between an Android mobile device and a desktop host. This document defines the **Wire Protocol v1** contract shared byte-for-byte between the Go desktop server and the Android client.

## 1. Transport Architecture & Ports

| Channel | Protocol | Default Port / Service | Purpose |
| :--- | :--- | :--- | :--- |
| Control (+ optional stream Audio) | TCP | `19554` | Session handshake, mute/gain control, bidirectional ping/pong & stats, and multiplexed audio in TCP-only / USB mode |
| Audio Data + FEC | UDP | `19555` | Low-latency unfragmented audio datagrams and 4+1 XOR FEC parity packets (Wi-Fi LAN & Wi-Fi Direct) |
| LAN Discovery | UDP | `19556` | Lightweight broadcast/unicast server discovery responder (`VOXRELAY_DISCOVER` -> JSON metadata) |
| Bluetooth Stream | Bluetooth Classic RFCOMM | SDP UUID `7a520001-8c3e-4d9a-b1f2-6e4c8a9b0101` (`"VoxRelay Audio"`) | Reliable stream transport multiplexing `VXRC` control frames and `VXRA` audio frames (Windows host via pure-Go `AF_BTH` / `BTHPROTO_RFCOMM`) |

Four transport modes are supported and negotiated during the `hello` / `hello_ack` handshake:

1. **UDP Mode (`"transport": "udp"`)** — Default over Wi-Fi / LAN. Control messages travel over TCP (`19554`), while audio and 4+1 XOR FEC packets travel over UDP (`19555`). The desktop server automatically learns the mobile client's UDP 4-tuple (`ip:port`) upon receiving the first valid uplink audio packet or zero-length UDP punch packet carrying the negotiated `session_id`.
2. **Wi-Fi Direct Mode (`"transport": "wifi_direct"`)** — Peer-to-peer Wi-Fi Direct link without a router. Uses the exact same TCP (`19554`) control + UDP (`19555`) audio data & 4+1 XOR FEC + adaptive jitter buffer pipeline as UDP mode, while tagging the session transport as `"wifi_direct"`.
3. **TCP Mode (`"transport": "tcp"`)** — Designed for USB tethering via `adb reverse tcp:19554 tcp:19554` or restrictive networks where UDP is blocked. Both control frames (`VXRC`) and binary audio frames (`VXRA`) are multiplexed on the single TCP connection. XOR FEC encoding and decoding are **disabled** in TCP mode because TCP already guarantees reliable, in-order delivery.
4. **Bluetooth RFCOMM Mode (`"transport": "bluetooth"`)** — Wireless fallback over Bluetooth Classic RFCOMM when neither Wi-Fi nor USB is available. The Windows desktop server opens an `AF_BTH` / `BTHPROTO_RFCOMM` socket bound to `BT_PORT_ANY` and publishes an SDP service record (`"VoxRelay Audio"`, UUID `7a520001-8c3e-4d9a-b1f2-6e4c8a9b0101`). Both `VXRC` control frames and `VXRA` audio frames are multiplexed on the RFCOMM stream with XOR FEC and jitter buffering **disabled** (identical reliable-stream framing to TCP mode).

### 1.1 LAN UDP Discovery (`UDP 19556`)

To allow Android clients to auto-discover desktop servers on the local subnet without manual IP entry, the desktop server listens on UDP port `19556` (configurable via `ServerConfig.DiscoveryPort`; degrades gracefully if already bound, or disabled via `DisableDiscovery`).

- **Probe (Client -> Broadcast/Unicast `:19556`)**: Any UDP datagram starting with the ASCII prefix `"VOXRELAY_DISCOVER"`.
- **Response (Server -> Client source IP:port)**: UTF-8 JSON object:
  ```json
  {
    "service": "voxrelay",
    "hostname": "VoxRelay-Desktop",
    "tcp_port": 19554,
    "udp_port": 19555,
    "bluetooth": true
  }
  ```

All multi-byte integer fields in binary headers are **Big-Endian (network byte order)**. Raw PCM16 audio samples inside payloads are **Little-Endian (`PCM16LE`)** to match native Android `AudioRecord`/`AudioTrack` and desktop audio APIs without byte-swapping.

---

## 2. TCP Stream Multiplexing

Every frame on the TCP stream begins with a 4-byte ASCII magic signature that uniquely identifies the frame type:

- `0x56585243` (`"VXRC"`): JSON Control Frame
- `0x56585241` (`"VXRA"`): Binary Audio / FEC Frame (identical to UDP datagram format)

To prevent vanished Wi-Fi peers from stalling audio callbacks or hanging sockets, TCP frame writes enforce a **2 s write deadline** (`DefaultTCPWriteTimeout`).

### 2.1 Control Frame (`VXRC`)

| Byte Offset | Size | Type | Description |
| :--- | :--- | :--- | :--- |
| `0..4` | 4 B | `uint32` BE | Magic `"VXRC"` (`0x56585243`) |
| `4..8` | 4 B | `uint32` BE | Payload byte length (`0` to `1048576` / 1 MiB) |
| `8..8+Len` | `Len` B | UTF-8 JSON | JSON Control Envelope |

#### JSON Envelope

```json
{
  "type": "hello | hello_ack | control | ping | pong | stats",
  "seq": 1,
  "ts_us": 1734000000000000,
  "payload": {}
}
```

#### Message Payloads

1. **`hello`** (Client -> Server, must be first message on TCP connection):
   ```json
   {
     "device_name": "Pixel 9 Pro",
     "client_version": "0.1.0",
     "mic_enabled": true,
     "speaker_enabled": true,
     "sample_rate": 48000,
     "mic_channels": 1,
     "speaker_channels": 2,
     "frame_ms": 5,
     "transport": "udp",
     "udp_port": 19555
   }
   ```

2. **`hello_ack`** (Server -> Client):
   ```json
   {
     "session_id": 123456,
     "accepted": true,
     "udp_port": 19555,
     "sample_rate": 48000,
     "mic_channels": 1,
     "speaker_channels": 2,
     "frame_ms": 5,
     "transport": "udp",
     "server_name": "VoxRelay-Desktop"
   }
   ```

3. **`control`** (Bidirectional state synchronization, **single DSP owner**):
   ```json
   {
     "mic_enabled": true,
     "speaker_enabled": true,
     "mic_muted": false,
     "speaker_muted": false,
     "mic_gain_db": 0.0,
     "speaker_volume": 1.0
   }
   ```
   - **Single DSP Owner Rule**: The **Android client** is the sole DSP owner for `mic_gain_db` (applied on mobile microphone capture before uplink transmission) and `speaker_volume` (applied on mobile speaker playback after downlink reception). The desktop host synchronizes and persists control state bidirectionally via `control` frames without double-applying gain or volume scaling.

4. **`ping` / `pong`** (Bidirectional heartbeat every 500 ms for RTT estimation & liveness):
   ```json
   {
     "client_ts_us": 1734000000000000,
     "server_ts_us": 1734000000001250
   }
   ```
   - Either peer may initiate `ping` with `client_ts_us` set to its monotonic/wall clock in microseconds (`server_ts_us: 0`).
   - The responder immediately replies with `pong` echoing `client_ts_us` unchanged and populating `server_ts_us` with its local microsecond timestamp.
   - If no `pong` is received within **4 s**, the server terminates the dead session cleanly.

5. **`stats`** (Bidirectional periodic telemetry every 1 s):
   ```json
   {
     "rtt_ms": 4.2,
     "uplink_loss_pct": 0.15,
     "uplink_jitter_ms": 1.8,
     "downlink_loss_pct": 0.0,
     "uplink_rms": 0.082,
     "downlink_rms": 0.145
   }
   ```
   - **Server -> Client**: Publishes measured RTT, uplink loss/jitter (from the desktop uplink jitter buffer), latest client-reported downlink loss, and uplink/downlink RMS levels.
   - **Client -> Server**: Reports observed `downlink_loss_pct` and `downlink_rms` from the Android downlink jitter buffer so the desktop UI displays end-to-end link health.

---

## 3. Binary Audio Packet (`VXRA`)

Used verbatim both as standalone UDP datagrams and as multiplexed TCP audio frames.

| Byte Offset | Size | Type | Field | Description |
| :--- | :--- | :--- | :--- | :--- |
| `0..4` | 4 B | `uint32` BE | `Magic` | `"VXRA"` (`0x56585241`) |
| `4` | 1 B | `uint8` | `VerFlags` | `(Version << 4) \| Flags`, where `Version = 1` |
| `5` | 1 B | `uint8` | `Channels` | `1` (mono) or `2` (stereo) |
| `6..8` | 2 B | `uint16` BE | `PayloadLen` | Payload length in bytes (`0` to `4096`) |
| `8..12` | 4 B | `uint32` BE | `SessionID` | Negotiated `session_id` from `hello_ack` |
| `12..16` | 4 B | `uint32` BE | `Seq` | Monotonic sequence number per direction (wraps at `2^32`); for FEC packets, `Seq = groupStartSeq` |
| `16..24` | 8 B | `uint64` BE | `TimestampUS` | Capture timestamp in microseconds |
| `24..24+PayloadLen` | `PayloadLen` B | `[]byte` | `Payload` | Audio samples, FEC parity block, or empty (`0` B) UDP punch |

### 3.1 `VerFlags` Bit Layout

```text
Bit:    7   6   5   4 | 3   2   1   0
      +---------------+---------------+
      |  Version (1)  | R | C | F | D |
      +---------------+---------------+
```

- **Bits 7..4 (`Version`)**: Protocol version (`0x1`, shifted left by 4 -> `0x10`).
- **Bit 0 (`0x01`, `D` - Direction)**: `0` = Uplink (Mobile Mic -> Desktop), `1` = Downlink (Desktop -> Mobile Speaker).
- **Bit 1 (`0x02`, `F` - IsFEC)**: `0` = Audio data packet, `1` = XOR FEC parity packet.
- **Bit 2 (`0x04`, `C` - Codec)**: `0` = Raw `PCM16LE`, `1` = Opus.
- **Bit 3 (`0x08`, `R` - Reserved)**: Must be `0` in v1.

### 3.2 Audio Data Payload (`IsFEC = 0`)

- **PCM16LE (`Codec = 0`)**: Interleaved signed 16-bit little-endian samples.
  - 5 ms @ 48 kHz mono: `240 samples * 1 ch * 2 B = 480 B` (504 B total datagram — unfragmented over Ethernet/Wi-Fi).
  - 5 ms @ 48 kHz stereo: `240 samples * 2 ch * 2 B = 960 B` (984 B total datagram — unfragmented over Ethernet/Wi-Fi).
- **UDP Punch Packet (`PayloadLen = 0`, `IsFEC = 0`)**: Sent by the mobile client over UDP immediately after receiving `hello_ack` so the desktop server learns the client's UDP source IP and port even before microphone audio starts.

---

## 4. Forward Error Correction (4+1 XOR FEC)

To recover from isolated Wi-Fi packet drops without retransmission latency, UDP-mode senders emit 1 XOR parity packet for every `G = 4` consecutive audio packets (`25%` overhead, 20 ms group span at 5 ms/frame so parity arrives before the 25 ms default jitter buffer playout deadline). FEC is disabled in reliable stream modes (`"tcp"` and `"bluetooth"`).

### 4.1 FEC Packet Header

- `Flags`: Same Direction and Codec bits as the protected audio packets, with `FlagFEC` (`0x02`) set.
- `Channels`: Same as the protected audio packets.
- `SessionID`: Current session ID.
- `Seq`: `groupStartSeq` (the `Seq` of the first audio packet in the group).
- `TimestampUS`: Timestamp of the last audio packet in the group.

### 4.2 FEC Payload Layout

| Byte Offset | Size | Type | Description |
| :--- | :--- | :--- | :--- |
| `0` | 1 B | `uint8` | `groupSize` (default `4`, valid `1..255`) |
| `1 .. 1 + 2*G` | `2*G` B | `G` x `uint16` BE | Original `PayloadLen` of each packet `0..G-1` in the group |
| `1 + 2*G .. end` | `maxLen` B | `[]byte` | Byte-wise XOR of all `G` payloads (shorter payloads zero-padded to `maxLen`) |

For 5 ms stereo PCM (`960 B`) with `G = 4`, the FEC payload is `1 + 8 + 960 = 969 B` (`993 B` total UDP datagram).

### 4.3 Single-Loss Recovery

If exactly 1 packet `k` in `[groupStartSeq, groupStartSeq + G - 1]` is missing when the FEC packet and the other `G - 1` packets have arrived:

1. Compute `recovered = parity XOR payload_i` for all present `i != k`.
2. Slice `recovered` to `lengths[k]`.
3. Reconstruct the `AudioPacket` with `Seq = groupStartSeq + k` and `Flags = fec.Flags &^ FlagFEC`.

---

## 5. Adaptive Jitter Buffer

Both the Android downlink receiver and the desktop UDP uplink receiver buffer incoming audio frames to absorb network jitter while bounding latency:

- **Target Delay Window**: `20 ms` minimum to `60 ms` maximum (default initial `25 ms`, i.e. 5 frames at 5 ms/frame).
- **Jitter Estimator**: RFC 3550 interarrival jitter `J += (|D| - J) / 16`, where `D = clamp((arrival_i - arrival_{i-1}) - (ts_i - ts_{i-1}), -500ms, +500ms)` to protect against NTP clock steps.
- **Adaptation**: Target delay tracks `clamp(20ms, 60ms, 20ms + 2.5 * J)`, expanding quickly on jitter bursts and decaying gently when the link stabilizes.
- **Reordering & Stale Drop**: Out-of-order packets ahead of `nextPlaySeq` are placed into their sequence slot; packets with `Seq < nextPlaySeq` (wrap-safe signed 32-bit comparison) are dropped as late.
- **FEC Integration**: Incoming data and 4+1 FEC packets feed the `FECDecoder`; recovered packets that are still ahead of `nextPlaySeq` are inserted directly into the playout buffer before their playout deadline.

---

## 6. Session Lifecycle

1. **TCP Connect & Handshake**: Client connects to TCP `19554` and sends `hello` within the server's handshake deadline (default `5 s`). Server generates a non-zero random `uint32` `session_id` and replies with `hello_ack`. All accepted TCP connections—including in-flight handshakes prior to `hello` completion—are tracked by the server and closed immediately on `Server.Stop()` so shutdown never hangs on stalled peers.
2. **UDP Peer Learning (UDP Mode)**: Client sends a zero-length `VXRA` punch packet (or initial uplink audio packet) to UDP `19555` carrying `session_id`. Server binds the client's UDP source address to the session and begins transmitting downlink audio to that address.
3. **Full-Duplex Streaming & Idle Gating**:
   - Uplink: Mobile Mic (with Android-owned `mic_gain_db` and local mute privacy gate) -> `VXRA` (`Direction = 0`) -> Desktop Server (reordered + 4+1 XOR FEC recovered via uplink JitterBuffer in UDP mode; direct in-order delivery with FEC bypassed in TCP mode).
   - Downlink: Desktop Audio (with idle stream gating when speaker output is disabled) -> `VXRA` (`Direction = 1`) -> Mobile Speaker (reordered + 4+1 XOR FEC recovered via downlink JitterBuffer in UDP mode, with Android-owned `speaker_volume`; direct in-order delivery with FEC bypassed in TCP mode).
   - When audio is idle or muted, jitter-buffer playout loops park with zero periodic timer wakeups until new frames arrive.
4. **Bidirectional Heartbeat & Telemetry**:
   - Both sides support `ping` / `pong` every `500 ms` for RTT estimation; missing `pong` replies for `4 s` terminate the dead session.
   - Both sides exchange `stats` every `1 s` (server publishes RTT, uplink loss/jitter, downlink loss, and RMS; client reports downlink loss and RMS).
5. **Teardown**: Closing the TCP connection, shutting down the server (`Stop()`), or hitting a `2 s` write deadline / `4 s` pong timeout terminates the session and any in-flight handshakes cleanly on both sides.

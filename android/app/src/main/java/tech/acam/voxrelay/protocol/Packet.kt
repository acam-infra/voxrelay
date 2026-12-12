package tech.acam.voxrelay.protocol

import org.json.JSONObject
import java.io.BufferedInputStream
import java.io.BufferedOutputStream
import java.io.DataInputStream
import java.io.EOFException
import java.io.IOException
import java.io.InputStream
import java.io.OutputStream
import java.net.DatagramPacket
import java.net.DatagramSocket
import java.net.InetAddress
import java.net.Socket
import java.net.SocketTimeoutException
import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.nio.charset.StandardCharsets

object WireConstants {
    const val DEFAULT_TCP_PORT: Int = 19554
    const val DEFAULT_UDP_PORT: Int = 19555
    const val DEFAULT_DISCOVERY_PORT: Int = 19556
    const val DISCOVERY_PROBE: String = "VOXRELAY_DISCOVER"
    const val BLUETOOTH_SERVICE_UUID: String = "7a520001-8c3e-4d9a-b1f2-6e4c8a9b0101"

    const val MAGIC_CONTROL: Int = 0x56585243 // "VXRC"
    const val MAGIC_AUDIO: Int = 0x56585241   // "VXRA"

    const val PROTOCOL_VERSION: Int = 1
    const val AUDIO_HEADER_SIZE: Int = 24
    const val MAX_CONTROL_LEN: Int = 1_048_576
    const val MAX_AUDIO_PAYLOAD_LEN: Int = 4096

    const val FLAG_DIRECTION_DOWNLINK: Int = 0x01
    const val FLAG_IS_FEC: Int = 0x02
    const val FLAG_CODEC_OPUS: Int = 0x04
    const val FLAG_RESERVED: Int = 0x08

    const val CLIENT_VERSION: String = "0.1.0"
    const val DEFAULT_SAMPLE_RATE: Int = 48000
    const val DEFAULT_MIC_CHANNELS: Int = 1
    const val DEFAULT_SPEAKER_CHANNELS: Int = 2
    const val DEFAULT_FRAME_MS: Int = 5

    const val TYPE_HELLO: String = "hello"
    const val TYPE_HELLO_ACK: String = "hello_ack"
    const val TYPE_CONTROL: String = "control"
    const val TYPE_PING: String = "ping"
    const val TYPE_PONG: String = "pong"
    const val TYPE_STATS: String = "stats"

    const val TRANSPORT_UDP: String = "udp"
    const val TRANSPORT_WIFI_DIRECT: String = "wifi_direct"
    const val TRANSPORT_BLUETOOTH: String = "bluetooth"
    const val TRANSPORT_TCP: String = "tcp"
}

/**
 * Binary Audio Packet (24-byte Big-Endian header + payload).
 *
 * Layout:
 * - [0..4]   Magic "VXRA" (0x56585241)
 * - [4]      VerFlags: (version << 4) | flags
 * - [5]      Channels (1 or 2)
 * - [6..8]   PayloadLen (uint16 BE, max 4096)
 * - [8..12]  SessionID (uint32 BE)
 * - [12..16] Seq (uint32 BE)
 * - [16..24] TimestampUS (uint64 BE)
 * - [24..]   Payload
 */
data class AudioPacket(
    val version: Int = WireConstants.PROTOCOL_VERSION,
    val flags: Int,
    val channels: Int,
    val sessionId: Long,
    val seq: Long,
    val timestampUs: Long,
    val payload: ByteArray
) {
    val isDownlink: Boolean get() = (flags and WireConstants.FLAG_DIRECTION_DOWNLINK) != 0
    val isUplink: Boolean get() = !isDownlink
    val isFec: Boolean get() = (flags and WireConstants.FLAG_IS_FEC) != 0
    val isOpus: Boolean get() = (flags and WireConstants.FLAG_CODEC_OPUS) != 0

    fun encode(): ByteArray {
        require(payload.size <= WireConstants.MAX_AUDIO_PAYLOAD_LEN) {
            "Audio payload exceeds max length: ${payload.size} > ${WireConstants.MAX_AUDIO_PAYLOAD_LEN}"
        }
        val out = ByteArray(WireConstants.AUDIO_HEADER_SIZE + payload.size)
        val buf = ByteBuffer.wrap(out).order(ByteOrder.BIG_ENDIAN)
        buf.putInt(WireConstants.MAGIC_AUDIO)
        buf.put((((version and 0x0F) shl 4) or (flags and 0x0F)).toByte())
        buf.put((channels and 0xFF).toByte())
        buf.putShort((payload.size and 0xFFFF).toShort())
        buf.putInt((sessionId and 0xFFFFFFFFL).toInt())
        buf.putInt((seq and 0xFFFFFFFFL).toInt())
        buf.putLong(timestampUs)
        buf.put(payload)
        return out
    }

    override fun equals(other: Any?): Boolean {
        if (this === other) return true
        if (other !is AudioPacket) return false
        return version == other.version &&
            flags == other.flags &&
            channels == other.channels &&
            sessionId == other.sessionId &&
            seq == other.seq &&
            timestampUs == other.timestampUs &&
            payload.contentEquals(other.payload)
    }

    override fun hashCode(): Int {
        var result = version
        result = 31 * result + flags
        result = 31 * result + channels
        result = 31 * result + sessionId.hashCode()
        result = 31 * result + seq.hashCode()
        result = 31 * result + timestampUs.hashCode()
        result = 31 * result + payload.contentHashCode()
        return result
    }

    companion object {
        fun decode(data: ByteArray, offset: Int = 0, length: Int = data.size - offset): AudioPacket {
            if (length < WireConstants.AUDIO_HEADER_SIZE) {
                throw IOException("Audio packet too short: $length < ${WireConstants.AUDIO_HEADER_SIZE}")
            }
            val buf = ByteBuffer.wrap(data, offset, length).order(ByteOrder.BIG_ENDIAN)
            val magic = buf.int
            if (magic != WireConstants.MAGIC_AUDIO) {
                throw IOException("Invalid audio magic: 0x${magic.toUInt().toString(16)}")
            }
            val verFlags = buf.get().toInt() and 0xFF
            val version = (verFlags ushr 4) and 0x0F
            val flags = verFlags and 0x0F
            if (version != WireConstants.PROTOCOL_VERSION) {
                throw IOException("Unsupported protocol version: $version")
            }
            val channels = buf.get().toInt() and 0xFF
            val payloadLen = buf.short.toInt() and 0xFFFF
            if (payloadLen > WireConstants.MAX_AUDIO_PAYLOAD_LEN) {
                throw IOException("Audio payload length exceeds maximum: $payloadLen")
            }
            if (length < WireConstants.AUDIO_HEADER_SIZE + payloadLen) {
                throw IOException("Truncated audio packet: have $length, need ${WireConstants.AUDIO_HEADER_SIZE + payloadLen}")
            }
            val sessionId = buf.int.toLong() and 0xFFFFFFFFL
            val seq = buf.int.toLong() and 0xFFFFFFFFL
            val timestampUs = buf.long
            val payload = ByteArray(payloadLen)
            buf.get(payload)
            return AudioPacket(
                version = version,
                flags = flags,
                channels = channels,
                sessionId = sessionId,
                seq = seq,
                timestampUs = timestampUs,
                payload = payload
            )
        }
    }
}

/**
 * JSON Control Frame envelope over TCP or Bluetooth RFCOMM stream:
 * `[4B Magic "VXRC" (0x56585243)][4B Length uint32 BE (max 1048576)][Length B UTF-8 JSON]`
 */
data class ControlFrame(
    val type: String,
    val seq: Long,
    val tsUs: Long,
    val payload: JSONObject
) {
    fun toJsonString(): String {
        val root = JSONObject()
        root.put("type", type)
        root.put("seq", seq)
        root.put("ts_us", tsUs)
        root.put("payload", payload)
        return root.toString()
    }

    fun encodeFrame(): ByteArray {
        val jsonBytes = toJsonString().toByteArray(StandardCharsets.UTF_8)
        require(jsonBytes.size <= WireConstants.MAX_CONTROL_LEN) {
            "Control frame exceeds max length: ${jsonBytes.size} > ${WireConstants.MAX_CONTROL_LEN}"
        }
        val out = ByteArray(8 + jsonBytes.size)
        val buf = ByteBuffer.wrap(out).order(ByteOrder.BIG_ENDIAN)
        buf.putInt(WireConstants.MAGIC_CONTROL)
        buf.putInt(jsonBytes.size)
        buf.put(jsonBytes)
        return out
    }

    companion object {
        fun fromJson(json: String): ControlFrame {
            val root = JSONObject(json)
            val type = root.getString("type")
            val seq = root.optLong("seq", 0L)
            val tsUs = root.optLong("ts_us", 0L)
            val payload = root.optJSONObject("payload") ?: JSONObject()
            return ControlFrame(type = type, seq = seq, tsUs = tsUs, payload = payload)
        }

        fun decodeFrame(data: ByteArray, offset: Int = 0, length: Int = data.size - offset): ControlFrame {
            if (length < 8) {
                throw IOException("Control frame too short: $length")
            }
            val buf = ByteBuffer.wrap(data, offset, length).order(ByteOrder.BIG_ENDIAN)
            val magic = buf.int
            if (magic != WireConstants.MAGIC_CONTROL) {
                throw IOException("Invalid control magic: 0x${magic.toUInt().toString(16)}")
            }
            val jsonLen = buf.int
            if (jsonLen < 0 || jsonLen > WireConstants.MAX_CONTROL_LEN) {
                throw IOException("Invalid control length: $jsonLen")
            }
            if (length < 8 + jsonLen) {
                throw IOException("Truncated control frame: have $length, need ${8 + jsonLen}")
            }
            val jsonStr = String(data, offset + 8, jsonLen, StandardCharsets.UTF_8)
            return fromJson(jsonStr)
        }
    }
}

data class HelloPayload(
    val deviceName: String,
    val clientVersion: String = WireConstants.CLIENT_VERSION,
    val micEnabled: Boolean = true,
    val speakerEnabled: Boolean = true,
    val sampleRate: Int = WireConstants.DEFAULT_SAMPLE_RATE,
    val micChannels: Int = WireConstants.DEFAULT_MIC_CHANNELS,
    val speakerChannels: Int = WireConstants.DEFAULT_SPEAKER_CHANNELS,
    val frameMs: Int = WireConstants.DEFAULT_FRAME_MS,
    val transport: String = WireConstants.TRANSPORT_UDP,
    val udpPort: Int = WireConstants.DEFAULT_UDP_PORT
) {
    fun toJson(): JSONObject = JSONObject().apply {
        put("device_name", deviceName)
        put("client_version", clientVersion)
        put("mic_enabled", micEnabled)
        put("speaker_enabled", speakerEnabled)
        put("sample_rate", sampleRate)
        put("mic_channels", micChannels)
        put("speaker_channels", speakerChannels)
        put("frame_ms", frameMs)
        put("transport", transport)
        put("udp_port", udpPort)
    }
}

data class HelloAckPayload(
    val sessionId: Long,
    val accepted: Boolean,
    val udpPort: Int,
    val sampleRate: Int,
    val micChannels: Int,
    val speakerChannels: Int,
    val frameMs: Int,
    val transport: String,
    val serverName: String
) {
    companion object {
        fun fromJson(json: JSONObject): HelloAckPayload = HelloAckPayload(
            sessionId = json.optLong("session_id", 0L) and 0xFFFFFFFFL,
            accepted = json.optBoolean("accepted", false),
            udpPort = json.optInt("udp_port", WireConstants.DEFAULT_UDP_PORT),
            sampleRate = json.optInt("sample_rate", WireConstants.DEFAULT_SAMPLE_RATE),
            micChannels = json.optInt("mic_channels", WireConstants.DEFAULT_MIC_CHANNELS),
            speakerChannels = json.optInt("speaker_channels", WireConstants.DEFAULT_SPEAKER_CHANNELS),
            frameMs = json.optInt("frame_ms", WireConstants.DEFAULT_FRAME_MS),
            transport = json.optString("transport", WireConstants.TRANSPORT_UDP),
            serverName = json.optString("server_name", "VoxRelay Server")
        )
    }
}

data class ControlPayload(
    val micEnabled: Boolean,
    val speakerEnabled: Boolean,
    val micMuted: Boolean,
    val speakerMuted: Boolean,
    val micGainDb: Double,
    val speakerVolume: Double
) {
    fun toJson(): JSONObject = JSONObject().apply {
        put("mic_enabled", micEnabled)
        put("speaker_enabled", speakerEnabled)
        put("mic_muted", micMuted)
        put("speaker_muted", speakerMuted)
        put("mic_gain_db", micGainDb)
        put("speaker_volume", speakerVolume)
    }

    companion object {
        fun fromJson(json: JSONObject): ControlPayload = ControlPayload(
            micEnabled = json.optBoolean("mic_enabled", true),
            speakerEnabled = json.optBoolean("speaker_enabled", true),
            micMuted = json.optBoolean("mic_muted", false),
            speakerMuted = json.optBoolean("speaker_muted", false),
            micGainDb = json.optDouble("mic_gain_db", 0.0),
            speakerVolume = json.optDouble("speaker_volume", 1.0)
        )
    }
}

data class PingPongPayload(
    val clientTsUs: Long,
    val serverTsUs: Long = 0L
) {
    fun toJson(): JSONObject = JSONObject().apply {
        put("client_ts_us", clientTsUs)
        put("server_ts_us", serverTsUs)
    }

    companion object {
        fun fromJson(json: JSONObject): PingPongPayload = PingPongPayload(
            clientTsUs = json.optLong("client_ts_us", 0L),
            serverTsUs = json.optLong("server_ts_us", 0L)
        )
    }
}

data class StatsPayload(
    val rttMs: Double,
    val uplinkLossPct: Double,
    val uplinkJitterMs: Double,
    val downlinkLossPct: Double,
    val uplinkRms: Double,
    val downlinkRms: Double
) {
    fun toJson(): JSONObject = JSONObject().apply {
        put("rtt_ms", rttMs)
        put("uplink_loss_pct", uplinkLossPct)
        put("uplink_jitter_ms", uplinkJitterMs)
        put("downlink_loss_pct", downlinkLossPct)
        put("uplink_rms", uplinkRms)
        put("downlink_rms", downlinkRms)
    }

    companion object {
        fun fromJson(json: JSONObject): StatsPayload = StatsPayload(
            rttMs = json.optDouble("rtt_ms", 0.0),
            uplinkLossPct = json.optDouble("uplink_loss_pct", 0.0),
            uplinkJitterMs = json.optDouble("uplink_jitter_ms", 0.0),
            downlinkLossPct = json.optDouble("downlink_loss_pct", 0.0),
            uplinkRms = json.optDouble("uplink_rms", 0.0),
            downlinkRms = json.optDouble("downlink_rms", 0.0)
        )
    }
}

sealed class TcpFrame {
    data class Control(val frame: ControlFrame) : TcpFrame()
    data class Audio(val packet: AudioPacket) : TcpFrame()
}

/**
 * Thread-safe multiplexed stream reader/writer supporting interleaved VXRC control frames
 * and VXRA binary audio packets over any reliable byte stream (TCP socket for USB adb reverse
 * or BluetoothSocket RFCOMM stream).
 */
class TcpStreamMux(
    inputStream: InputStream,
    outputStream: OutputStream
) {
    constructor(socket: Socket) : this(socket.getInputStream(), socket.getOutputStream())

    private val input = DataInputStream(BufferedInputStream(inputStream, 16384))
    private val output = BufferedOutputStream(outputStream, 16384)
    private val writeLock = Any()

    /**
     * Reads the next frame from the stream.
     * Returns null on clean EOF at a frame boundary.
     */
    fun readFrame(): TcpFrame? {
        val firstByte = input.read()
        if (firstByte == -1) return null

        val magicBytes = ByteArray(4)
        magicBytes[0] = firstByte.toByte()
        input.readFully(magicBytes, 1, 3)
        val magic = ByteBuffer.wrap(magicBytes).order(ByteOrder.BIG_ENDIAN).int

        return when (magic) {
            WireConstants.MAGIC_CONTROL -> {
                val len = input.readInt()
                if (len < 0 || len > WireConstants.MAX_CONTROL_LEN) {
                    throw IOException("Invalid control frame length: $len")
                }
                val jsonBytes = ByteArray(len)
                input.readFully(jsonBytes)
                val frame = ControlFrame.fromJson(String(jsonBytes, StandardCharsets.UTF_8))
                TcpFrame.Control(frame)
            }

            WireConstants.MAGIC_AUDIO -> {
                val restHeader = ByteArray(WireConstants.AUDIO_HEADER_SIZE - 4)
                input.readFully(restHeader)
                val fullHeader = ByteArray(WireConstants.AUDIO_HEADER_SIZE)
                System.arraycopy(magicBytes, 0, fullHeader, 0, 4)
                System.arraycopy(restHeader, 0, fullHeader, 4, restHeader.size)

                val hBuf = ByteBuffer.wrap(fullHeader).order(ByteOrder.BIG_ENDIAN)
                hBuf.position(6)
                val payloadLen = hBuf.short.toInt() and 0xFFFF
                if (payloadLen > WireConstants.MAX_AUDIO_PAYLOAD_LEN) {
                    throw IOException("Invalid TCP audio payload length: $payloadLen")
                }
                val fullPacket = ByteArray(WireConstants.AUDIO_HEADER_SIZE + payloadLen)
                System.arraycopy(fullHeader, 0, fullPacket, 0, WireConstants.AUDIO_HEADER_SIZE)
                input.readFully(fullPacket, WireConstants.AUDIO_HEADER_SIZE, payloadLen)
                TcpFrame.Audio(AudioPacket.decode(fullPacket))
            }

            else -> throw IOException("Unknown TCP stream magic: 0x${magic.toUInt().toString(16)}")
        }
    }

    fun writeControl(frame: ControlFrame) {
        val encoded = frame.encodeFrame()
        synchronized(writeLock) {
            output.write(encoded)
            output.flush()
        }
    }

    fun writeAudio(packet: AudioPacket) {
        val encoded = packet.encode()
        synchronized(writeLock) {
            output.write(encoded)
            output.flush()
        }
    }
}

/**
 * Low-latency UDP socket helper for sending and receiving VXRA AudioPackets.
 */
class UdpAudioSocket(
    localPort: Int = 0,
    soTimeoutMs: Int = 250
) : AutoCloseable {
    val socket: DatagramSocket = DatagramSocket(localPort).apply {
        soTimeout = soTimeoutMs
        try {
            sendBufferSize = 65536
            receiveBufferSize = 65536
        } catch (_: Exception) {
        }
    }

    val boundPort: Int get() = socket.localPort

    fun send(packet: AudioPacket, address: InetAddress, port: Int) {
        val bytes = packet.encode()
        val datagram = DatagramPacket(bytes, bytes.size, address, port)
        socket.send(datagram)
    }

    fun receive(buffer: ByteArray = ByteArray(WireConstants.AUDIO_HEADER_SIZE + WireConstants.MAX_AUDIO_PAYLOAD_LEN)): AudioPacket? {
        val datagram = DatagramPacket(buffer, buffer.size)
        return try {
            socket.receive(datagram)
            AudioPacket.decode(datagram.data, datagram.offset, datagram.length)
        } catch (_: SocketTimeoutException) {
            null
        } catch (e: EOFException) {
            null
        }
    }

    override fun close() {
        socket.close()
    }
}

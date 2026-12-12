package tech.acam.voxrelay.protocol

import java.io.IOException
import java.nio.ByteBuffer
import java.nio.ByteOrder

/**
 * 4+1 XOR Forward Error Correction (FEC) codec matching VoxRelay Wire Protocol v1.
 * A 4-packet group spans 20 ms at 5 ms/frame, fitting inside the 25 ms jitter buffer.
 *
 * FEC Payload layout:
 * - [0]                        groupSize (uint8, default 4)
 * - [1 .. 1 + groupSize * 2]   original lengths of each packet in the group (uint16 BE)
 * - [1 + groupSize * 2 ..]     maxLen bytes of XOR parity
 */
object FecConstants {
    const val DEFAULT_FEC_GROUP_SIZE: Int = 4
    const val DEFAULT_GROUP_SIZE: Int = DEFAULT_FEC_GROUP_SIZE
}

data class FecBlock(
    val baseSeq: Long,
    val groupSize: Int,
    val fecPayload: ByteArray
) {
    override fun equals(other: Any?): Boolean {
        if (this === other) return true
        if (other !is FecBlock) return false
        return baseSeq == other.baseSeq &&
            groupSize == other.groupSize &&
            fecPayload.contentEquals(other.fecPayload)
    }

    override fun hashCode(): Int {
        var result = baseSeq.hashCode()
        result = 31 * result + groupSize
        result = 31 * result + fecPayload.contentHashCode()
        return result
    }
}

data class DecodedFecPayload(
    val groupSize: Int,
    val originalLengths: IntArray,
    val parity: ByteArray
) {
    override fun equals(other: Any?): Boolean {
        if (this === other) return true
        if (other !is DecodedFecPayload) return false
        return groupSize == other.groupSize &&
            originalLengths.contentEquals(other.originalLengths) &&
            parity.contentEquals(other.parity)
    }

    override fun hashCode(): Int {
        var result = groupSize
        result = 31 * result + originalLengths.contentHashCode()
        result = 31 * result + parity.contentHashCode()
        return result
    }
}

data class RecoveredPacket(
    val seq: Long,
    val payload: ByteArray
) {
    override fun equals(other: Any?): Boolean {
        if (this === other) return true
        if (other !is RecoveredPacket) return false
        return seq == other.seq && payload.contentEquals(other.payload)
    }

    override fun hashCode(): Int {
        var result = seq.hashCode()
        result = 31 * result + payload.contentHashCode()
        return result
    }
}

/**
 * Three-state recovery outcome for a single XOR FEC parity block:
 * - [Recovered]: exactly 1 packet was missing and has been reconstructed.
 * - [Complete]: all packets in the group are already present (parity block can be evicted).
 * - [Insufficient]: 2 or more packets are missing (keep waiting for more data packets).
 */
sealed class FecRecoverResult {
    data class Recovered(val packet: RecoveredPacket) : FecRecoverResult()
    data object Complete : FecRecoverResult()
    data object Insufficient : FecRecoverResult()
}

/**
 * Accumulates [groupSize] consecutive audio packets and emits 1 XOR parity block.
 * Enforces strict uint32 +1 sequence continuity so parity blocks never span sequence gaps.
 */
class FecEncoder(
    val groupSize: Int = FecConstants.DEFAULT_FEC_GROUP_SIZE
) {
    init {
        require(groupSize in 1..255) { "FEC groupSize must be in 1..255, got $groupSize" }
    }

    private var baseSeq: Long = 0L
    private var expectedNextSeq: Long = 0L
    private val payloads = ArrayList<ByteArray>(groupSize)

    fun reset() {
        payloads.clear()
        baseSeq = 0L
        expectedNextSeq = 0L
    }

    /**
     * Adds an outgoing packet payload. Enforces strict uint32 +1 continuity; if [seq] does not
     * match [expectedNextSeq], resets the partial XOR group and starts fresh at [seq].
     * Returns a completed [FecBlock] every [groupSize] consecutive packets.
     */
    fun addPacket(seq: Long, payload: ByteArray): FecBlock? {
        val maskedSeq = seq and 0xFFFFFFFFL
        if (payloads.isNotEmpty() && maskedSeq != expectedNextSeq) {
            reset()
        }
        if (payloads.isEmpty()) {
            baseSeq = maskedSeq
        }
        payloads.add(payload.copyOf())
        expectedNextSeq = (maskedSeq + 1L) and 0xFFFFFFFFL

        if (payloads.size < groupSize) {
            return null
        }

        val maxLen = payloads.maxOf { it.size }
        val headerSize = 1 + groupSize * 2
        val out = ByteArray(headerSize + maxLen)
        val buf = ByteBuffer.wrap(out).order(ByteOrder.BIG_ENDIAN)
        buf.put((groupSize and 0xFF).toByte())
        for (pkt in payloads) {
            buf.putShort((pkt.size and 0xFFFF).toShort())
        }

        val parityOffset = headerSize
        for (pkt in payloads) {
            for (i in pkt.indices) {
                out[parityOffset + i] = (out[parityOffset + i].toInt() xor pkt[i].toInt()).toByte()
            }
        }

        val block = FecBlock(
            baseSeq = baseSeq,
            groupSize = groupSize,
            fecPayload = out
        )
        reset()
        return block
    }
}

/**
 * Decodes XOR FEC payloads and recovers a single missing packet within a group.
 */
object FecDecoder {
    fun decodePayload(fecPayload: ByteArray): DecodedFecPayload {
        if (fecPayload.isEmpty()) {
            throw IOException("Empty FEC payload")
        }
        val groupSize = fecPayload[0].toInt() and 0xFF
        if (groupSize == 0) {
            throw IOException("Invalid FEC groupSize: 0")
        }
        val headerSize = 1 + groupSize * 2
        if (fecPayload.size < headerSize) {
            throw IOException("Truncated FEC payload: have ${fecPayload.size}, need at least $headerSize")
        }
        val buf = ByteBuffer.wrap(fecPayload).order(ByteOrder.BIG_ENDIAN)
        buf.position(1)
        val lengths = IntArray(groupSize)
        var maxOriginalLen = 0
        for (i in 0 until groupSize) {
            val len = buf.short.toInt() and 0xFFFF
            lengths[i] = len
            if (len > maxOriginalLen) maxOriginalLen = len
        }
        val parityLen = fecPayload.size - headerSize
        if (parityLen < maxOriginalLen) {
            throw IOException("FEC parity shorter than max original length: $parityLen < $maxOriginalLen")
        }
        val parity = fecPayload.copyOfRange(headerSize, fecPayload.size)
        return DecodedFecPayload(
            groupSize = groupSize,
            originalLengths = lengths,
            parity = parity
        )
    }

    /**
     * Attempts single-loss recovery for a FEC group starting at [baseSeq].
     * - Returns [FecRecoverResult.Recovered] if and only if exactly 1 packet in
     *   `[baseSeq, baseSeq + groupSize)` is absent from [receivedBySeq].
     * - Returns [FecRecoverResult.Complete] if all packets in the group are already present.
     * - Returns [FecRecoverResult.Insufficient] if 2 or more packets are missing.
     */
    fun tryRecover(
        baseSeq: Long,
        fecPayload: ByteArray,
        receivedBySeq: Map<Long, ByteArray>
    ): FecRecoverResult {
        val decoded = decodePayload(fecPayload)
        var missingIndex = -1
        var missingSeq = -1L

        for (i in 0 until decoded.groupSize) {
            val seq = (baseSeq + i) and 0xFFFFFFFFL
            if (!receivedBySeq.containsKey(seq)) {
                if (missingIndex != -1) {
                    // More than 1 packet lost in this group; cannot recover yet.
                    return FecRecoverResult.Insufficient
                }
                missingIndex = i
                missingSeq = seq
            }
        }

        if (missingIndex == -1) {
            // All packets already present; parity block can be evicted immediately.
            return FecRecoverResult.Complete
        }

        val recovered = decoded.parity.copyOf()
        for (i in 0 until decoded.groupSize) {
            if (i == missingIndex) continue
            val seq = (baseSeq + i) and 0xFFFFFFFFL
            val pkt = receivedBySeq[seq] ?: return FecRecoverResult.Insufficient
            val limit = minOf(pkt.size, recovered.size)
            for (k in 0 until limit) {
                recovered[k] = (recovered[k].toInt() xor pkt[k].toInt()).toByte()
            }
        }

        val originalLen = decoded.originalLengths[missingIndex]
        if (originalLen > recovered.size) {
            return FecRecoverResult.Insufficient
        }
        return FecRecoverResult.Recovered(
            RecoveredPacket(
                seq = missingSeq,
                payload = recovered.copyOf(originalLen)
            )
        )
    }
}

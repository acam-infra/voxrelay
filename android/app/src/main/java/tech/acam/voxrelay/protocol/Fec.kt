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
 * Accumulates [groupSize] consecutive audio packets and emits 1 XOR parity block.
 */
class FecEncoder(
    val groupSize: Int = FecConstants.DEFAULT_FEC_GROUP_SIZE
) {
    init {
        require(groupSize in 1..255) { "FEC groupSize must be in 1..255, got $groupSize" }
    }

    private var baseSeq: Long = 0L
    private val payloads = ArrayList<ByteArray>(groupSize)

    fun reset() {
        payloads.clear()
        baseSeq = 0L
    }

    /**
     * Adds an outgoing packet payload. Returns a completed [FecBlock] every [groupSize] packets.
     */
    fun addPacket(seq: Long, payload: ByteArray): FecBlock? {
        val maskedSeq = seq and 0xFFFFFFFFL
        if (payloads.isEmpty()) {
            baseSeq = maskedSeq
        }
        payloads.add(payload.copyOf())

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
        payloads.clear()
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
     * Returns [RecoveredPacket] if and only if exactly 1 packet in `[baseSeq, baseSeq + groupSize)`
     * is absent from [receivedBySeq]; returns null if 0 packets are missing or >= 2 packets are missing.
     */
    fun tryRecover(
        baseSeq: Long,
        fecPayload: ByteArray,
        receivedBySeq: Map<Long, ByteArray>
    ): RecoveredPacket? {
        val decoded = decodePayload(fecPayload)
        var missingIndex = -1
        var missingSeq = -1L

        for (i in 0 until decoded.groupSize) {
            val seq = (baseSeq + i) and 0xFFFFFFFFL
            if (!receivedBySeq.containsKey(seq)) {
                if (missingIndex != -1) {
                    // More than 1 packet lost in this group; cannot recover.
                    return null
                }
                missingIndex = i
                missingSeq = seq
            }
        }

        if (missingIndex == -1) {
            // All packets already present.
            return null
        }

        val recovered = decoded.parity.copyOf()
        for (i in 0 until decoded.groupSize) {
            if (i == missingIndex) continue
            val seq = (baseSeq + i) and 0xFFFFFFFFL
            val pkt = receivedBySeq[seq] ?: return null
            val limit = minOf(pkt.size, recovered.size)
            for (k in 0 until limit) {
                recovered[k] = (recovered[k].toInt() xor pkt[k].toInt()).toByte()
            }
        }

        val originalLen = decoded.originalLengths[missingIndex]
        if (originalLen > recovered.size) {
            return null
        }
        return RecoveredPacket(
            seq = missingSeq,
            payload = recovered.copyOf(originalLen)
        )
    }
}

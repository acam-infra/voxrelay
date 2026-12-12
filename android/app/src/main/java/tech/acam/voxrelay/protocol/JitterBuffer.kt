package tech.acam.voxrelay.protocol

import kotlin.math.abs
import kotlin.math.max
import kotlin.math.min
import kotlin.math.pow

data class JitterStats(
    val bufferedFrames: Int,
    val targetDelayMs: Int,
    val jitterMs: Double,
    val lossPct: Double,
    val recoveredFecPackets: Long,
    val totalReceived: Long,
    val lostPackets: Long,
    val underrunCount: Long
) {
    /** Backwards-compatible alias for [lostPackets]. */
    val totalLost: Long get() = lostPackets
}

/**
 * Adaptive jitter buffer (20-60 ms) for downlink PC -> Mobile Speaker PCM16LE playback.
 * Supports sequence reordering, 4+1 XOR FEC single-loss recovery with immediate Complete
 * parity eviction, underrun recovery, and smooth fade-out PLC.
 */
class JitterBuffer(
    private val frameMs: Int = WireConstants.DEFAULT_FRAME_MS,
    private val expectedFrameBytes: Int = 960, // 5ms @ 48kHz stereo PCM16LE
    minDelayMs: Int = 20,
    maxDelayMs: Int = 60,
    initialDelayMs: Int = 25
) {
    private val minFrames: Int = max(1, minDelayMs / frameMs)
    private val maxFrames: Int = max(minFrames, maxDelayMs / frameMs)
    private val initialFrames: Int = (initialDelayMs / frameMs).coerceIn(minFrames, maxFrames)
    private var targetFrames: Int = initialFrames

    private val lock = Any()

    // Active playback queue keyed by uint32 seq (stored as masked Long).
    private val playoutQueue = HashMap<Long, ByteArray>()

    // Recent packet history kept for FEC recovery even after a packet was played.
    private val fecHistory = LinkedHashMap<Long, ByteArray>(64)

    // Pending FEC blocks keyed by baseSeq.
    private val pendingFec = LinkedHashMap<Long, ByteArray>(16)

    internal val pendingFecCount: Int
        get() = synchronized(lock) { pendingFec.size }

    private var initialized: Boolean = false
    private var prebuffering: Boolean = true
    private var nextPlaySeq: Long = 0L

    private var lastGoodFrame: ByteArray? = null
    private var consecutiveLosses: Int = 0
    private var consecutiveUnderruns: Int = 0
    private var steadyFramesCount: Int = 0

    // Inter-arrival jitter estimator (RFC 3550 style, in ms).
    private var lastArrivalMs: Double = -1.0
    private var lastPacketTsMs: Double = -1.0
    private var jitterEstimateMs: Double = 0.0

    // Telemetry counters (true packet losses kept separate from empty-buffer underruns).
    private var totalReceived: Long = 0L
    private var lostPackets: Long = 0L
    private var underrunCount: Long = 0L
    private var recoveredFecPackets: Long = 0L

    fun reset() = synchronized(lock) {
        playoutQueue.clear()
        fecHistory.clear()
        pendingFec.clear()
        initialized = false
        prebuffering = true
        nextPlaySeq = 0L
        lastGoodFrame = null
        consecutiveLosses = 0
        consecutiveUnderruns = 0
        steadyFramesCount = 0
        lastArrivalMs = -1.0
        lastPacketTsMs = -1.0
        jitterEstimateMs = 0.0
        totalReceived = 0L
        lostPackets = 0L
        underrunCount = 0L
        recoveredFecPackets = 0L
        targetFrames = initialFrames
    }

    fun pushPacket(packet: AudioPacket, arrivalTimeMs: Double = System.nanoTime() / 1_000_000.0) {
        if (packet.isFec) {
            pushFec(packet)
        } else {
            pushAudio(packet, arrivalTimeMs)
        }
    }

    fun pushAudio(packet: AudioPacket, arrivalTimeMs: Double = System.nanoTime() / 1_000_000.0) = synchronized(lock) {
        val seq = packet.seq and 0xFFFFFFFFL
        val payloadCopy = packet.payload.copyOf()

        updateJitterEstimate(packet.timestampUs / 1000.0, arrivalTimeMs)
        storeFecHistory(seq, payloadCopy)

        if (!initialized) {
            initialized = true
            nextPlaySeq = seq
            prebuffering = true
        }

        val diff = seqDiff(seq, nextPlaySeq)
        if (diff >= 0) {
            if (!playoutQueue.containsKey(seq)) {
                playoutQueue[seq] = payloadCopy
                totalReceived++
            }
            if (prebuffering && playoutQueue.size >= targetFrames) {
                prebuffering = false
                consecutiveUnderruns = 0
            }
        } else {
            // Arrived too late for playback, but still useful for FEC recovery of later packets.
            totalReceived++
        }

        // Check if this packet unlocks recovery or completes any pending FEC block.
        tryRecoverPendingFecLocked()

        // Cap excessive queue growth to bound latency.
        trimOverflowLocked()
    }

    fun pushFec(packet: AudioPacket) = synchronized(lock) {
        val baseSeq = packet.seq and 0xFFFFFFFFL
        val payloadCopy = packet.payload.copyOf()
        pendingFec[baseSeq] = payloadCopy
        while (pendingFec.size > 16) {
            val oldestKey = pendingFec.keys.first()
            pendingFec.remove(oldestKey)
        }
        tryRecoverPendingFecLocked()
    }

    /**
     * Pops the next PCM16LE frame for AudioTrack playback.
     * Returns PLC fade-out or silence if prebuffering or if the frame is missing.
     *
     * Only increments [nextPlaySeq] and [lostPackets] when newer packets exist ahead in
     * [playoutQueue]. On a true empty-buffer underrun, increments [underrunCount] (leaving
     * [lostPackets] unaffected), holds [nextPlaySeq] so resuming packets are not discarded
     * as late, and re-enters prebuffering after 3 consecutive underruns.
     */
    fun popFrame(): ByteArray = synchronized(lock) {
        if (!initialized || prebuffering) {
            return ByteArray(expectedFrameBytes)
        }

        // Attempt last-chance FEC recovery before declaring a loss or underrun.
        if (!playoutQueue.containsKey(nextPlaySeq)) {
            tryRecoverPendingFecLocked()
        }

        val frame = playoutQueue.remove(nextPlaySeq)
        if (frame != null) {
            nextPlaySeq = (nextPlaySeq + 1L) and 0xFFFFFFFFL
            lastGoodFrame = frame
            consecutiveLosses = 0
            consecutiveUnderruns = 0
            steadyFramesCount++
            // Slowly decay target buffer depth when stream is steady.
            if (steadyFramesCount >= 200) {
                steadyFramesCount = 0
                val desiredFromJitter = ((jitterEstimateMs * 2.0) / frameMs).toInt() + minFrames
                val desired = desiredFromJitter.coerceIn(minFrames, maxFrames)
                if (targetFrames > desired) {
                    targetFrames--
                }
            }
            return frame
        }

        // Determine if newer packets exist ahead in the queue (true packet loss vs empty underrun).
        val highestSeq = playoutQueue.keys.maxWithOrNull { a, b -> seqDiff(a, b) }
        val hasNewerPackets = highestSeq != null && seqDiff(highestSeq, nextPlaySeq) > 0

        consecutiveLosses++
        steadyFramesCount = 0

        if (targetFrames < maxFrames) {
            targetFrames = min(maxFrames, targetFrames + 1)
        }

        if (hasNewerPackets) {
            lostPackets++
            nextPlaySeq = (nextPlaySeq + 1L) and 0xFFFFFFFFL
            consecutiveUnderruns = 0

            // If we hit a sustained gap (e.g. >= 8 consecutive misses) and packets exist ahead,
            // fast-forward to the earliest available buffered packet.
            if (consecutiveLosses >= 8 && playoutQueue.isNotEmpty()) {
                val earliest = playoutQueue.keys.minWithOrNull { a, b -> seqDiff(a, b) }
                if (earliest != null) {
                    nextPlaySeq = earliest
                    prebuffering = playoutQueue.size < targetFrames
                    consecutiveLosses = 0
                }
            }
        } else {
            // True empty-buffer underrun: track separately from packet loss and hold nextPlaySeq.
            underrunCount++
            consecutiveUnderruns++
            if (consecutiveUnderruns >= 3) {
                prebuffering = true
                consecutiveUnderruns = 0
            }
        }

        return concealMissingFrame(consecutiveLosses)
    }

    fun getStats(): JitterStats = synchronized(lock) {
        val total = totalReceived + lostPackets
        val lossPct = if (total > 0L) (lostPackets.toDouble() * 100.0 / total.toDouble()) else 0.0
        JitterStats(
            bufferedFrames = playoutQueue.size,
            targetDelayMs = targetFrames * frameMs,
            jitterMs = jitterEstimateMs,
            lossPct = lossPct,
            recoveredFecPackets = recoveredFecPackets,
            totalReceived = totalReceived,
            lostPackets = lostPackets,
            underrunCount = underrunCount
        )
    }

    private fun storeFecHistory(seq: Long, payload: ByteArray) {
        fecHistory[seq] = payload
        while (fecHistory.size > 96) {
            val oldestKey = fecHistory.keys.first()
            fecHistory.remove(oldestKey)
        }
    }

    private fun tryRecoverPendingFecLocked() {
        if (pendingFec.isEmpty()) return
        val resolvedKeys = ArrayList<Long>()
        for ((baseSeq, fecPayload) in pendingFec) {
            val result = try {
                FecDecoder.tryRecover(baseSeq, fecPayload, fecHistory)
            } catch (_: Exception) {
                resolvedKeys.add(baseSeq)
                continue
            }
            when (result) {
                is FecRecoverResult.Recovered -> {
                    val recovered = result.packet
                    storeFecHistory(recovered.seq, recovered.payload)
                    if (!initialized) {
                        initialized = true
                        nextPlaySeq = recovered.seq
                    }
                    if (seqDiff(recovered.seq, nextPlaySeq) >= 0 && !playoutQueue.containsKey(recovered.seq)) {
                        playoutQueue[recovered.seq] = recovered.payload
                        recoveredFecPackets++
                        totalReceived++
                        if (prebuffering && playoutQueue.size >= targetFrames) {
                            prebuffering = false
                            consecutiveUnderruns = 0
                        }
                    }
                    resolvedKeys.add(baseSeq)
                }

                is FecRecoverResult.Complete -> {
                    // All packets in this FEC group are present; evict immediately to avoid re-parsing.
                    resolvedKeys.add(baseSeq)
                }

                is FecRecoverResult.Insufficient -> {
                    // Two or more packets missing; keep parity block until more packets arrive.
                }
            }
        }
        for (key in resolvedKeys) {
            pendingFec.remove(key)
        }
    }

    private fun updateJitterEstimate(packetTsMs: Double, arrivalMs: Double) {
        if (lastArrivalMs >= 0.0 && lastPacketTsMs >= 0.0) {
            val d = abs((arrivalMs - lastArrivalMs) - (packetTsMs - lastPacketTsMs))
            // Clamp outliers so reconnect spikes don't pin jitter forever.
            val clampedD = d.coerceAtMost(200.0)
            jitterEstimateMs += (clampedD - jitterEstimateMs) / 16.0
            val desired = (((jitterEstimateMs * 2.5) / frameMs).toInt() + minFrames)
                .coerceIn(minFrames, maxFrames)
            if (desired > targetFrames) {
                targetFrames = desired
            }
        }
        lastArrivalMs = arrivalMs
        lastPacketTsMs = packetTsMs
    }

    private fun trimOverflowLocked() {
        val maxAllowed = maxFrames + 4
        while (playoutQueue.size > maxAllowed) {
            val oldest = playoutQueue.keys.minWithOrNull { a, b -> seqDiff(a, b) } ?: break
            playoutQueue.remove(oldest)
            if (seqDiff(oldest, nextPlaySeq) >= 0) {
                nextPlaySeq = (oldest + 1L) and 0xFFFFFFFFL
            }
        }
    }

    /**
     * Smooth exponential fade-out of the last good PCM16LE frame for up to 6 consecutive losses,
     * followed by digital silence. Guards against lossRun <= 0 to prevent gain > 1.0 pop artifacts.
     */
    internal fun concealMissingFrame(lossRun: Int): ByteArray {
        if (lossRun <= 0 || lossRun > 6) {
            return ByteArray(expectedFrameBytes)
        }
        val prev = lastGoodFrame
        if (prev == null || prev.size < 2) {
            return ByteArray(expectedFrameBytes)
        }
        val out = ByteArray(prev.size)
        val gainStart = 0.72.pow((lossRun - 1).toDouble())
        val gainEnd = 0.72.pow(lossRun.toDouble())
        val sampleCount = prev.size / 2
        for (i in 0 until sampleCount) {
            val lo = prev[i * 2].toInt() and 0xFF
            val hi = prev[i * 2 + 1].toInt()
            val sample = (hi shl 8) or lo
            val t = i.toDouble() / sampleCount.toDouble()
            val gain = gainStart + (gainEnd - gainStart) * t
            val faded = (sample * gain).toInt().coerceIn(Short.MIN_VALUE.toInt(), Short.MAX_VALUE.toInt())
            out[i * 2] = (faded and 0xFF).toByte()
            out[i * 2 + 1] = ((faded ushr 8) and 0xFF).toByte()
        }
        return out
    }

    companion object {
        /**
         * Signed difference (a - b) in uint32 sequence space.
         */
        fun seqDiff(a: Long, b: Long): Int {
            return ((a and 0xFFFFFFFFL) - (b and 0xFFFFFFFFL)).toInt()
        }
    }
}

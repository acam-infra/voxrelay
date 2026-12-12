package tech.acam.voxrelay.protocol

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.io.ByteArrayInputStream
import java.io.ByteArrayOutputStream
import java.nio.ByteBuffer
import java.nio.ByteOrder
import kotlin.math.abs

class ProtocolTest {

    @Test
    fun audioPacket_exactWireFormatAndRoundTrip() {
        val pcm = ByteArray(480) { (it * 7 and 0xFF).toByte() }
        val flags = WireConstants.FLAG_DIRECTION_DOWNLINK or WireConstants.FLAG_CODEC_OPUS
        val sessionId = 0xDEADBEEFL // > Int.MAX_VALUE to verify uint32 handling
        val seq = 0x80000042L
        val tsUs = 1_734_000_000_123_456L

        val packet = AudioPacket(
            version = WireConstants.PROTOCOL_VERSION,
            flags = flags,
            channels = 2,
            sessionId = sessionId,
            seq = seq,
            timestampUs = tsUs,
            payload = pcm
        )

        val encoded = packet.encode()
        assertEquals(WireConstants.AUDIO_HEADER_SIZE + pcm.size, encoded.size)

        // Verify exact Big-Endian wire offsets matching Go Track A.
        val buf = ByteBuffer.wrap(encoded).order(ByteOrder.BIG_ENDIAN)
        assertEquals(0x56585241, buf.int) // "VXRA"
        assertEquals(((1 shl 4) or flags), buf.get().toInt() and 0xFF)
        assertEquals(2, buf.get().toInt() and 0xFF)
        assertEquals(480, buf.short.toInt() and 0xFFFF)
        assertEquals(sessionId, buf.int.toLong() and 0xFFFFFFFFL)
        assertEquals(seq, buf.int.toLong() and 0xFFFFFFFFL)
        assertEquals(tsUs, buf.long)

        val decoded = AudioPacket.decode(encoded)
        assertEquals(packet, decoded)
        assertTrue(decoded.isDownlink)
        assertFalse(decoded.isFec)
        assertTrue(decoded.isOpus)
        assertArrayEquals(pcm, decoded.payload)
    }

    @Test
    fun controlFrame_exactWireFormatAndPayloads() {
        val hello = HelloPayload(
            deviceName = "Pixel 9",
            clientVersion = "0.1.0",
            micEnabled = true,
            speakerEnabled = true,
            sampleRate = 48000,
            micChannels = 1,
            speakerChannels = 2,
            frameMs = 5,
            transport = "tcp",
            udpPort = 19555
        )
        val frame = ControlFrame(
            type = WireConstants.TYPE_HELLO,
            seq = 1L,
            tsUs = 987654321L,
            payload = hello.toJson()
        )

        val encoded = frame.encodeFrame()
        val buf = ByteBuffer.wrap(encoded).order(ByteOrder.BIG_ENDIAN)
        assertEquals(0x56585243, buf.int) // "VXRC"
        val jsonLen = buf.int
        assertEquals(encoded.size - 8, jsonLen)

        val decoded = ControlFrame.decodeFrame(encoded)
        assertEquals(WireConstants.TYPE_HELLO, decoded.type)
        assertEquals(1L, decoded.seq)
        assertEquals(987654321L, decoded.tsUs)
        assertEquals("Pixel 9", decoded.payload.getString("device_name"))
        assertEquals("tcp", decoded.payload.getString("transport"))
        assertEquals(48000, decoded.payload.getInt("sample_rate"))
        assertEquals(5, decoded.payload.getInt("frame_ms"))
    }

    @Test
    fun tcpStreamMux_interleavedControlAndAudioFrames() {
        val out = ByteArrayOutputStream()
        val writer = TcpStreamMux(ByteArrayInputStream(ByteArray(0)), out)

        val ctrl = ControlFrame(
            type = WireConstants.TYPE_PING,
            seq = 7L,
            tsUs = 1000L,
            payload = PingPongPayload(clientTsUs = 123456L, serverTsUs = 0L).toJson()
        )
        val audio = AudioPacket(
            flags = WireConstants.FLAG_DIRECTION_DOWNLINK,
            channels = 2,
            sessionId = 42L,
            seq = 99L,
            timestampUs = 555555L,
            payload = ByteArray(960) { (it and 0xFF).toByte() }
        )

        writer.writeControl(ctrl)
        writer.writeAudio(audio)

        val reader = TcpStreamMux(ByteArrayInputStream(out.toByteArray()), ByteArrayOutputStream())
        val first = reader.readFrame()
        val second = reader.readFrame()
        val eof = reader.readFrame()

        assertTrue(first is TcpFrame.Control)
        assertEquals(WireConstants.TYPE_PING, (first as TcpFrame.Control).frame.type)
        assertEquals(123456L, PingPongPayload.fromJson(first.frame.payload).clientTsUs)

        assertTrue(second is TcpFrame.Audio)
        assertEquals(audio, (second as TcpFrame.Audio).packet)

        assertNull(eof)
    }

    @Test
    fun fecEncoder_defaultGroupSizeIsFour() {
        assertEquals(4, FecConstants.DEFAULT_FEC_GROUP_SIZE)
        assertEquals(4, FecConstants.DEFAULT_GROUP_SIZE)

        val encoder = FecEncoder()
        assertEquals(4, encoder.groupSize)
        var block: FecBlock? = null
        for (i in 0 until 4) {
            block = encoder.addPacket(10L + i, ByteArray(480) { ((i + it) and 0xFF).toByte() })
            if (i < 3) assertNull(block)
        }
        assertNotNull(block)
        assertEquals(10L, block!!.baseSeq)
        assertEquals(4, block.groupSize)
    }

    @Test
    fun fecEncoderAndDecoder_recoversSingleLossWithExactWireLayout() {
        val encoder = FecEncoder(groupSize = 12)
        val packets = ArrayList<ByteArray>(12)
        var block: FecBlock? = null

        for (i in 0 until 12) {
            // Mix lengths slightly to test original-length table + parity padding.
            val len = if (i == 5) 470 else 480
            val data = ByteArray(len) { idx -> ((i * 31 + idx * 13) and 0xFF).toByte() }
            packets.add(data)
            block = encoder.addPacket(100L + i, data)
            if (i < 11) {
                assertNull(block)
            }
        }

        assertNotNull(block)
        val fecBlock = block!!
        assertEquals(100L, fecBlock.baseSeq)
        assertEquals(12, fecBlock.groupSize)
        // [1B groupSize][12 * 2B lengths][480B parity] = 505 bytes
        assertEquals(1 + 12 * 2 + 480, fecBlock.fecPayload.size)

        // All packets present -> Complete.
        val allReceived = HashMap<Long, ByteArray>()
        for (i in 0 until 12) {
            allReceived[100L + i] = packets[i]
        }
        assertEquals(
            FecRecoverResult.Complete,
            FecDecoder.tryRecover(100L, fecBlock.fecPayload, allReceived)
        )

        // Drop packet index 5 (seq 105) -> Recovered.
        val received = HashMap(allReceived)
        received.remove(105L)
        val result = FecDecoder.tryRecover(100L, fecBlock.fecPayload, received)
        assertTrue(result is FecRecoverResult.Recovered)
        val recovered = (result as FecRecoverResult.Recovered).packet
        assertEquals(105L, recovered.seq)
        assertArrayEquals(packets[5], recovered.payload)

        // Drop a second packet (index 8) -> single-parity XOR must return Insufficient.
        received.remove(108L)
        assertEquals(
            FecRecoverResult.Insufficient,
            FecDecoder.tryRecover(100L, fecBlock.fecPayload, received)
        )
    }

    @Test
    fun fecEncoder_resetsPartialGroupOnSequenceGapAndHandlesUint32Wrap() {
        val encoder = FecEncoder(groupSize = 4)

        // Feed partial group (seq 10, 11), then introduce a sequence gap to seq 15.
        assertNull(encoder.addPacket(10L, ByteArray(480) { 0x11 }))
        assertNull(encoder.addPacket(11L, ByteArray(480) { 0x22 }))

        // Gap at seq 15 must reset the partial group and start fresh at baseSeq = 15.
        val groupPayloads = (0 until 4).map { idx ->
            ByteArray(480) { b -> ((idx + 1) * 29 + b and 0xFF).toByte() }
        }
        assertNull(encoder.addPacket(15L, groupPayloads[0]))
        assertNull(encoder.addPacket(16L, groupPayloads[1]))
        assertNull(encoder.addPacket(17L, groupPayloads[2]))
        val block = encoder.addPacket(18L, groupPayloads[3])

        assertNotNull(block)
        assertEquals(15L, block!!.baseSeq)
        assertEquals(4, block.groupSize)

        // Verify parity recovers seq 16 cleanly (proving seq 10/11 did not contaminate XOR state).
        val received = mapOf(
            15L to groupPayloads[0],
            17L to groupPayloads[2],
            18L to groupPayloads[3]
        )
        val result = FecDecoder.tryRecover(block.baseSeq, block.fecPayload, received)
        assertTrue(result is FecRecoverResult.Recovered)
        val recovered = (result as FecRecoverResult.Recovered).packet
        assertEquals(16L, recovered.seq)
        assertArrayEquals(groupPayloads[1], recovered.payload)

        // Verify uint32 wraparound continuity: 0xFFFFFFFE -> 0xFFFFFFFF -> 0 -> 1.
        val wrapPayloads = (0 until 4).map { idx ->
            ByteArray(480) { b -> ((idx + 5) * 19 + b and 0xFF).toByte() }
        }
        assertNull(encoder.addPacket(0xFFFFFFFEL, wrapPayloads[0]))
        assertNull(encoder.addPacket(0xFFFFFFFFL, wrapPayloads[1]))
        assertNull(encoder.addPacket(0L, wrapPayloads[2]))
        val wrapBlock = encoder.addPacket(1L, wrapPayloads[3])
        assertNotNull(wrapBlock)
        assertEquals(0xFFFFFFFEL, wrapBlock!!.baseSeq)
    }

    @Test
    fun fecDecoder_threeStateCompleteEvictsPendingFecInJitterBuffer() {
        val jb = JitterBuffer(
            frameMs = 5,
            expectedFrameBytes = 960,
            minDelayMs = 20,
            maxDelayMs = 60,
            initialDelayMs = 20
        )
        val encoder = FecEncoder(groupSize = 4)
        val originals = (0 until 4).map { i ->
            ByteArray(960) { b -> ((i + 3) * 23 + b and 0xFF).toByte() }
        }
        var fecBlock: FecBlock? = null
        for (i in 0 until 4) {
            fecBlock = encoder.addPacket(i.toLong(), originals[i])
        }
        assertNotNull(fecBlock)

        // Push all 4 audio packets first, then push their FEC parity block.
        // FecDecoder returns Complete -> JitterBuffer MUST immediately evict from pendingFec.
        for (i in 0 until 4) {
            jb.pushPacket(
                AudioPacket(
                    flags = WireConstants.FLAG_DIRECTION_DOWNLINK,
                    channels = 2,
                    sessionId = 1L,
                    seq = i.toLong(),
                    timestampUs = i * 5000L,
                    payload = originals[i]
                ),
                arrivalTimeMs = i * 5.0
            )
        }
        jb.pushPacket(
            AudioPacket(
                flags = WireConstants.FLAG_DIRECTION_DOWNLINK or WireConstants.FLAG_IS_FEC,
                channels = 2,
                sessionId = 1L,
                seq = fecBlock!!.baseSeq,
                timestampUs = 20_000L,
                payload = fecBlock.fecPayload
            )
        )
        assertEquals(0, jb.pendingFecCount)
        assertEquals(0L, jb.getStats().recoveredFecPackets)

        // Second group (seq 4..7): push FEC while 2 packets are missing -> Insufficient (retained).
        val group2 = (0 until 4).map { i ->
            ByteArray(960) { b -> ((i + 11) * 17 + b and 0xFF).toByte() }
        }
        var fecBlock2: FecBlock? = null
        for (i in 0 until 4) {
            fecBlock2 = encoder.addPacket(4L + i, group2[i])
        }
        jb.pushPacket(
            AudioPacket(
                flags = WireConstants.FLAG_DIRECTION_DOWNLINK,
                channels = 2,
                sessionId = 1L,
                seq = 4L,
                timestampUs = 20_000L,
                payload = group2[0]
            ),
            arrivalTimeMs = 20.0
        )
        jb.pushPacket(
            AudioPacket(
                flags = WireConstants.FLAG_DIRECTION_DOWNLINK,
                channels = 2,
                sessionId = 1L,
                seq = 5L,
                timestampUs = 25_000L,
                payload = group2[1]
            ),
            arrivalTimeMs = 25.0
        )
        jb.pushPacket(
            AudioPacket(
                flags = WireConstants.FLAG_DIRECTION_DOWNLINK or WireConstants.FLAG_IS_FEC,
                channels = 2,
                sessionId = 1L,
                seq = fecBlock2!!.baseSeq,
                timestampUs = 40_000L,
                payload = fecBlock2.fecPayload
            )
        )
        assertEquals(1, jb.pendingFecCount)

        // Push seq 7 (leaving only seq 6 missing) -> Recovered and evicted immediately.
        jb.pushPacket(
            AudioPacket(
                flags = WireConstants.FLAG_DIRECTION_DOWNLINK,
                channels = 2,
                sessionId = 1L,
                seq = 7L,
                timestampUs = 35_000L,
                payload = group2[3]
            ),
            arrivalTimeMs = 35.0
        )
        assertEquals(0, jb.pendingFecCount)
        assertEquals(1L, jb.getStats().recoveredFecPackets)
    }

    @Test
    fun jitterBuffer_reordersPacketsAndRecoversViaFec() {
        val jb = JitterBuffer(
            frameMs = 5,
            expectedFrameBytes = 960,
            minDelayMs = 20,
            maxDelayMs = 60,
            initialDelayMs = 20
        )
        val encoder = FecEncoder(groupSize = 12)
        val originals = ArrayList<ByteArray>(12)
        var fecBlock: FecBlock? = null

        for (i in 0 until 12) {
            val payload = ByteArray(960) { idx -> ((i + 1) * 17 + idx and 0xFF).toByte() }
            originals.add(payload)
            fecBlock = encoder.addPacket(i.toLong(), payload)
        }

        // Push packets 0..11 with seq 2 & 1 swapped (out of order) and seq 5 dropped.
        val order = listOf(0, 2, 1, 3, 4, 6, 7, 8, 9, 10, 11)
        for (seq in order) {
            jb.pushPacket(
                AudioPacket(
                    flags = WireConstants.FLAG_DIRECTION_DOWNLINK,
                    channels = 2,
                    sessionId = 1L,
                    seq = seq.toLong(),
                    timestampUs = seq * 5000L,
                    payload = originals[seq]
                ),
                arrivalTimeMs = seq * 5.0
            )
        }

        // Push the FEC parity packet -> should recover missing seq 5 before playout reaches it.
        jb.pushPacket(
            AudioPacket(
                flags = WireConstants.FLAG_DIRECTION_DOWNLINK or WireConstants.FLAG_IS_FEC,
                channels = 2,
                sessionId = 1L,
                seq = fecBlock!!.baseSeq,
                timestampUs = 60_000L,
                payload = fecBlock.fecPayload
            )
        )

        for (seq in 0 until 12) {
            val played = jb.popFrame()
            assertArrayEquals("Mismatch at seq $seq", originals[seq], played)
        }

        val stats = jb.getStats()
        assertEquals(1L, stats.recoveredFecPackets)
        assertEquals(0L, stats.lostPackets)
        assertEquals(0L, stats.totalLost)
        assertEquals(0L, stats.underrunCount)
    }

    @Test
    fun jitterBuffer_plcFadesOutToSilenceOnUnrecoveredLoss() {
        val jb = JitterBuffer(
            frameMs = 5,
            expectedFrameBytes = 16,
            minDelayMs = 10,
            maxDelayMs = 60,
            initialDelayMs = 10
        )

        // Constant non-zero PCM16LE tone (sample = 10000).
        fun makeFrame(): ByteArray {
            val bytes = ByteArray(16)
            for (i in 0 until 8) {
                bytes[i * 2] = (10000 and 0xFF).toByte()
                bytes[i * 2 + 1] = ((10000 ushr 8) and 0xFF).toByte()
            }
            return bytes
        }

        jb.pushAudio(AudioPacket(flags = WireConstants.FLAG_DIRECTION_DOWNLINK, channels = 2, sessionId = 1L, seq = 0L, timestampUs = 0L, payload = makeFrame()), 0.0)
        jb.pushAudio(AudioPacket(flags = WireConstants.FLAG_DIRECTION_DOWNLINK, channels = 2, sessionId = 1L, seq = 1L, timestampUs = 5000L, payload = makeFrame()), 5.0)

        // Pop 2 valid frames.
        assertArrayEquals(makeFrame(), jb.popFrame())
        assertArrayEquals(makeFrame(), jb.popFrame())

        // Next frame is missing -> should fade down (smaller amplitude than 10000, > 0).
        val plc1 = jb.popFrame()
        val firstSample = ((plc1[1].toInt() shl 8) or (plc1[0].toInt() and 0xFF))
        val lastSample = ((plc1[15].toInt() shl 8) or (plc1[14].toInt() and 0xFF))
        assertTrue("Expected attenuated PLC sample, got $lastSample", abs(lastSample) in 1 until abs(firstSample))

        // After > 6 consecutive losses, PLC must output pure silence.
        var silent = ByteArray(16)
        repeat(7) {
            silent = jb.popFrame()
        }
        assertArrayEquals(ByteArray(16), silent)
    }

    @Test
    fun jitterBuffer_recoversFromUnderrunWithoutPermanentSilence() {
        val jb = JitterBuffer(
            frameMs = 5,
            expectedFrameBytes = 16,
            minDelayMs = 10,
            maxDelayMs = 30,
            initialDelayMs = 10
        )

        fun makeTaggedFrame(tag: Int): ByteArray {
            val sample = (1000 + tag * 100)
            val bytes = ByteArray(16)
            for (i in 0 until 8) {
                bytes[i * 2] = (sample and 0xFF).toByte()
                bytes[i * 2 + 1] = ((sample ushr 8) and 0xFF).toByte()
            }
            return bytes
        }

        // Initial 2 frames exit prebuffering (targetFrames = 2).
        val f0 = makeTaggedFrame(0)
        val f1 = makeTaggedFrame(1)
        jb.pushAudio(AudioPacket(flags = WireConstants.FLAG_DIRECTION_DOWNLINK, channels = 2, sessionId = 1L, seq = 0L, timestampUs = 0L, payload = f0), 0.0)
        jb.pushAudio(AudioPacket(flags = WireConstants.FLAG_DIRECTION_DOWNLINK, channels = 2, sessionId = 1L, seq = 1L, timestampUs = 5000L, payload = f1), 5.0)

        assertArrayEquals(f0, jb.popFrame())
        assertArrayEquals(f1, jb.popFrame())

        // Simulate a 10-frame (50 ms) empty-buffer underrun: nextPlaySeq must be held at 2
        // and prebuffering re-entered after 3 consecutive underruns.
        repeat(10) {
            jb.popFrame()
        }

        // Empty-buffer underruns must increment underrunCount, NOT lostPackets.
        val underrunStats = jb.getStats()
        assertEquals(0L, underrunStats.lostPackets)
        assertEquals(3L, underrunStats.underrunCount)

        // Sender resumes cleanly at seq = 2..7 (enough to satisfy expanded targetFrames <= 6).
        val resumed = (2..7).map { seq -> seq to makeTaggedFrame(seq) }
        for ((seq, payload) in resumed) {
            jb.pushAudio(
                AudioPacket(
                    flags = WireConstants.FLAG_DIRECTION_DOWNLINK,
                    channels = 2,
                    sessionId = 1L,
                    seq = seq.toLong(),
                    timestampUs = seq * 5000L,
                    payload = payload
                ),
                arrivalTimeMs = 100.0 + seq * 5.0
            )
        }

        // Playout must resume with seq 2..7 verbatim instead of permanent silence.
        for ((seq, payload) in resumed) {
            assertArrayEquals("Expected resumed frame at seq $seq", payload, jb.popFrame())
        }
    }

    @Test
    fun jitterBuffer_concealMissingFrameZeroReturnsSilence() {
        val jb = JitterBuffer(
            frameMs = 5,
            expectedFrameBytes = 16,
            minDelayMs = 10,
            maxDelayMs = 60,
            initialDelayMs = 10
        )

        val tone = ByteArray(16)
        for (i in 0 until 8) {
            tone[i * 2] = (12000 and 0xFF).toByte()
            tone[i * 2 + 1] = ((12000 ushr 8) and 0xFF).toByte()
        }

        // Populate lastGoodFrame with non-zero audio.
        jb.pushAudio(AudioPacket(flags = WireConstants.FLAG_DIRECTION_DOWNLINK, channels = 2, sessionId = 1L, seq = 0L, timestampUs = 0L, payload = tone), 0.0)
        jb.pushAudio(AudioPacket(flags = WireConstants.FLAG_DIRECTION_DOWNLINK, channels = 2, sessionId = 1L, seq = 1L, timestampUs = 5000L, payload = tone), 5.0)
        assertArrayEquals(tone, jb.popFrame())

        // lossRun <= 0 (including 0) and > 6 must return pure digital silence (no +39% gain pop).
        val silence = ByteArray(16)
        assertArrayEquals(silence, jb.concealMissingFrame(0))
        assertArrayEquals(silence, jb.concealMissingFrame(-1))
        assertArrayEquals(silence, jb.concealMissingFrame(7))
    }
}

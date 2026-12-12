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

        // Drop packet index 5 (seq 105) and recover.
        val received = HashMap<Long, ByteArray>()
        for (i in 0 until 12) {
            if (i != 5) {
                received[100L + i] = packets[i]
            }
        }

        val recovered = FecDecoder.tryRecover(100L, fecBlock.fecPayload, received)
        assertNotNull(recovered)
        assertEquals(105L, recovered!!.seq)
        assertArrayEquals(packets[5], recovered.payload)

        // Drop a second packet (index 8) -> single-parity XOR must return null.
        received.remove(108L)
        assertNull(FecDecoder.tryRecover(100L, fecBlock.fecPayload, received))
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
        assertEquals(0L, stats.totalLost)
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

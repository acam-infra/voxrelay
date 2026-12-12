package tech.acam.voxrelay.audio

import android.annotation.SuppressLint
import android.content.Context
import android.media.AudioAttributes
import android.media.AudioDeviceCallback
import android.media.AudioDeviceInfo
import android.media.AudioFormat
import android.media.AudioManager
import android.media.AudioRecord
import android.media.AudioTrack
import android.media.MediaRecorder
import android.media.audiofx.AcousticEchoCanceler
import android.os.Build
import android.os.Process
import android.util.Log
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicReference
import kotlin.math.max
import kotlin.math.pow
import kotlin.math.sqrt
import kotlin.math.tanh

/**
 * Full-duplex low-latency PCM16LE audio engine:
 * - Capture: 48 kHz mono, 5 ms (240 samples / 480 bytes), VOICE_COMMUNICATION + hardware AEC
 *   when using device speakerphone, automatically bypassing to raw MIC when a wired or Bluetooth
 *   headset is connected.
 * - Playback: 48 kHz stereo, 5 ms (240 frames / 960 bytes), AudioTrack PERFORMANCE_MODE_LOW_LATENCY.
 * - Software mic gain (dB) with soft-knee peak limiter, speaker volume scaling, and live RMS meters.
 */
class FullDuplexAudioEngine(
    context: Context,
    private val sampleRate: Int = 48000,
    private val frameMs: Int = 5
) {
    private val appContext = context.applicationContext
    private val audioManager = appContext.getSystemService(Context.AUDIO_SERVICE) as AudioManager

    val micSamplesPerFrame: Int = (sampleRate * frameMs) / 1000         // 240
    val micBytesPerFrame: Int = micSamplesPerFrame * 2                  // 480 (mono PCM16LE)
    val speakerFramesPerPacket: Int = (sampleRate * frameMs) / 1000     // 240
    val speakerSamplesPerPacket: Int = speakerFramesPerPacket * 2       // 480 (stereo)
    val speakerBytesPerFrame: Int = speakerSamplesPerPacket * 2         // 960 (stereo PCM16LE)

    private val captureRunning = AtomicBoolean(false)
    private val playbackRunning = AtomicBoolean(false)

    @Volatile var micMuted: Boolean = false
    @Volatile var speakerMuted: Boolean = false
    @Volatile var micGainDb: Float = 0f
    @Volatile var speakerVolume: Float = 1.0f

    @Volatile var uplinkRms: Float = 0f
        private set
    @Volatile var downlinkRms: Float = 0f
        private set
    @Volatile var headsetConnected: Boolean = false
        private set
    @Volatile var aecActive: Boolean = false
        private set

    private var captureThread: Thread? = null
    private var playbackThread: Thread? = null

    private var audioRecord: AudioRecord? = null
    private var aec: AcousticEchoCanceler? = null
    private var audioTrack: AudioTrack? = null

    private val onUplinkFrameRef = AtomicReference<((ByteArray, Float) -> Unit)?>(null)
    private val onHeadsetChangedRef = AtomicReference<((Boolean) -> Unit)?>(null)
    private val deviceCallbackRegistered = AtomicBoolean(false)

    private val audioDeviceCallback = object : AudioDeviceCallback() {
        override fun onAudioDevicesAdded(addedDevices: Array<out AudioDeviceInfo>?) {
            refreshHeadsetState()
        }

        override fun onAudioDevicesRemoved(removedDevices: Array<out AudioDeviceInfo>?) {
            refreshHeadsetState()
        }
    }

    init {
        headsetConnected = isExternalHeadsetConnected()
    }

    fun registerDeviceMonitor(onChanged: ((Boolean) -> Unit)? = null) {
        onHeadsetChangedRef.set(onChanged)
        if (deviceCallbackRegistered.compareAndSet(false, true)) {
            audioManager.registerAudioDeviceCallback(audioDeviceCallback, null)
            refreshHeadsetState()
        }
    }

    fun unregisterDeviceMonitor() {
        onHeadsetChangedRef.set(null)
        if (deviceCallbackRegistered.compareAndSet(true, false)) {
            try {
                audioManager.unregisterAudioDeviceCallback(audioDeviceCallback)
            } catch (_: Exception) {
            }
        }
    }

    private fun refreshHeadsetState() {
        val connected = isExternalHeadsetConnected()
        val changed = connected != headsetConnected
        headsetConnected = connected
        if (changed) {
            onHeadsetChangedRef.get()?.invoke(connected)
        }
    }

    fun isExternalHeadsetConnected(): Boolean {
        val outputs = audioManager.getDevices(AudioManager.GET_DEVICES_OUTPUTS)
        for (device in outputs) {
            val type = device.type
            if (type == AudioDeviceInfo.TYPE_WIRED_HEADSET ||
                type == AudioDeviceInfo.TYPE_WIRED_HEADPHONES ||
                type == AudioDeviceInfo.TYPE_USB_HEADSET ||
                type == AudioDeviceInfo.TYPE_BLUETOOTH_A2DP ||
                type == AudioDeviceInfo.TYPE_BLUETOOTH_SCO
            ) {
                return true
            }
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S &&
                type == AudioDeviceInfo.TYPE_BLE_HEADSET
            ) {
                return true
            }
        }
        return false
    }

    @SuppressLint("MissingPermission")
    fun startCapture(
        speakerActive: Boolean,
        onUplinkFrame: (pcm16Le: ByteArray, rms: Float) -> Unit
    ): Boolean {
        if (captureRunning.get()) {
            onUplinkFrameRef.set(onUplinkFrame)
            return true
        }
        onUplinkFrameRef.set(onUplinkFrame)

        val useHeadsetBypass = isExternalHeadsetConnected()
        headsetConnected = useHeadsetBypass
        val useVoiceComm = speakerActive && !useHeadsetBypass
        val audioSource = if (useVoiceComm) {
            MediaRecorder.AudioSource.VOICE_COMMUNICATION
        } else {
            MediaRecorder.AudioSource.MIC
        }

        val minBuf = AudioRecord.getMinBufferSize(
            sampleRate,
            AudioFormat.CHANNEL_IN_MONO,
            AudioFormat.ENCODING_PCM_16BIT
        )
        if (minBuf <= 0) {
            Log.e(TAG, "Invalid AudioRecord minBufferSize: $minBuf")
            return false
        }
        val bufferSize = max(minBuf, micBytesPerFrame * 4)

        val record = try {
            AudioRecord.Builder()
                .setAudioSource(audioSource)
                .setAudioFormat(
                    AudioFormat.Builder()
                        .setSampleRate(sampleRate)
                        .setChannelMask(AudioFormat.CHANNEL_IN_MONO)
                        .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                        .build()
                )
                .setBufferSizeInBytes(bufferSize)
                .build()
        } catch (e: SecurityException) {
            Log.e(TAG, "RECORD_AUDIO permission missing", e)
            return false
        } catch (e: Exception) {
            Log.e(TAG, "Failed to create AudioRecord", e)
            return false
        }

        if (record.state != AudioRecord.STATE_INITIALIZED) {
            Log.e(TAG, "AudioRecord failed to initialize")
            record.release()
            return false
        }

        var createdAec: AcousticEchoCanceler? = null
        if (useVoiceComm && AcousticEchoCanceler.isAvailable()) {
            try {
                createdAec = AcousticEchoCanceler.create(record.audioSessionId)?.apply {
                    enabled = true
                }
            } catch (e: Exception) {
                Log.w(TAG, "Failed to attach AcousticEchoCanceler", e)
            }
        }
        aec = createdAec
        aecActive = createdAec?.enabled == true
        audioRecord = record

        captureRunning.set(true)
        record.startRecording()

        captureThread = Thread({
            Process.setThreadPriority(Process.THREAD_PRIORITY_URGENT_AUDIO)
            val shortBuf = ShortArray(micSamplesPerFrame)
            while (captureRunning.get()) {
                val read = record.read(shortBuf, 0, shortBuf.size, AudioRecord.READ_BLOCKING)
                if (read <= 0) {
                    if (read < 0) {
                        Log.w(TAG, "AudioRecord.read error: $read")
                    }
                    continue
                }
                val outBytes = ByteArray(read * 2)
                val rms = processMicFrame(
                    samples = shortBuf,
                    count = read,
                    muted = micMuted,
                    gainDb = micGainDb,
                    outPcm16Le = outBytes
                )
                uplinkRms = rms
                onUplinkFrameRef.get()?.invoke(outBytes, rms)
            }
        }, "VoxRelay-AudioCapture").apply {
            isDaemon = true
            start()
        }
        return true
    }

    fun stopCapture() {
        captureRunning.set(false)
        val record = audioRecord
        audioRecord = null
        try {
            record?.stop()
        } catch (_: Exception) {
        }
        try {
            captureThread?.join(300)
        } catch (_: InterruptedException) {
        }
        captureThread = null
        try {
            aec?.release()
        } catch (_: Exception) {
        }
        aec = null
        aecActive = false
        try {
            record?.release()
        } catch (_: Exception) {
        }
        uplinkRms = 0f
    }

    fun startPlayback(
        micActive: Boolean,
        provideDownlinkFrame: () -> ByteArray
    ): Boolean {
        if (playbackRunning.get()) return true

        val useHeadset = isExternalHeadsetConnected()
        headsetConnected = useHeadset
        val useVoiceRoute = micActive && !useHeadset

        val minBuf = AudioTrack.getMinBufferSize(
            sampleRate,
            AudioFormat.CHANNEL_OUT_STEREO,
            AudioFormat.ENCODING_PCM_16BIT
        )
        if (minBuf <= 0) {
            Log.e(TAG, "Invalid AudioTrack minBufferSize: $minBuf")
            return false
        }
        val bufferSize = max(minBuf, speakerBytesPerFrame * 4)

        val attributes = AudioAttributes.Builder()
            .setUsage(
                if (useVoiceRoute) AudioAttributes.USAGE_VOICE_COMMUNICATION
                else AudioAttributes.USAGE_MEDIA
            )
            .setContentType(
                if (useVoiceRoute) AudioAttributes.CONTENT_TYPE_SPEECH
                else AudioAttributes.CONTENT_TYPE_MUSIC
            )
            .build()

        val format = AudioFormat.Builder()
            .setSampleRate(sampleRate)
            .setChannelMask(AudioFormat.CHANNEL_OUT_STEREO)
            .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
            .build()

        val track = try {
            AudioTrack.Builder()
                .setAudioAttributes(attributes)
                .setAudioFormat(format)
                .setTransferMode(AudioTrack.MODE_STREAM)
                .setPerformanceMode(AudioTrack.PERFORMANCE_MODE_LOW_LATENCY)
                .setBufferSizeInBytes(bufferSize)
                .build()
        } catch (e: Exception) {
            Log.e(TAG, "Failed to create AudioTrack", e)
            return false
        }

        if (track.state != AudioTrack.STATE_INITIALIZED) {
            Log.e(TAG, "AudioTrack failed to initialize")
            track.release()
            return false
        }

        audioTrack = track
        playbackRunning.set(true)
        track.play()

        playbackThread = Thread({
            Process.setThreadPriority(Process.THREAD_PRIORITY_URGENT_AUDIO)
            while (playbackRunning.get()) {
                val rawFrame = provideDownlinkFrame()
                val scaledFrame = ByteArray(rawFrame.size)
                val rms = processSpeakerFrame(
                    inPcm16Le = rawFrame,
                    muted = speakerMuted,
                    volume = speakerVolume,
                    outPcm16Le = scaledFrame
                )
                downlinkRms = rms
                val written = track.write(scaledFrame, 0, scaledFrame.size, AudioTrack.WRITE_BLOCKING)
                if (written < 0) {
                    Log.w(TAG, "AudioTrack.write error: $written")
                }
            }
        }, "VoxRelay-AudioPlayback").apply {
            isDaemon = true
            start()
        }
        return true
    }

    fun stopPlayback() {
        playbackRunning.set(false)
        val track = audioTrack
        audioTrack = null
        try {
            track?.pause()
            track?.flush()
            track?.stop()
        } catch (_: Exception) {
        }
        try {
            playbackThread?.join(300)
        } catch (_: InterruptedException) {
        }
        playbackThread = null
        try {
            track?.release()
        } catch (_: Exception) {
        }
        downlinkRms = 0f
    }

    fun stopAll() {
        stopCapture()
        stopPlayback()
    }

    fun release() {
        stopAll()
        unregisterDeviceMonitor()
    }

    companion object {
        private const val TAG = "FullDuplexAudioEngine"

        /**
         * Applies software dB gain + soft-knee peak limiter and packs PCM16LE bytes.
         * Returns normalized RMS in [0.0, 1.0].
         */
        fun processMicFrame(
            samples: ShortArray,
            count: Int,
            muted: Boolean,
            gainDb: Float,
            outPcm16Le: ByteArray
        ): Float {
            if (muted || count <= 0) {
                outPcm16Le.fill(0)
                return 0f
            }
            val linearGain = 10.0.pow(gainDb.toDouble() / 20.0)
            var sumSq = 0.0
            for (i in 0 until count) {
                val normalized = (samples[i].toDouble() / 32768.0) * linearGain
                // Soft-knee peak limiter above 0.88 to prevent harsh digital clipping.
                val limited = if (normalized > 0.88 || normalized < -0.88) {
                    val sign = if (normalized >= 0.0) 1.0 else -1.0
                    val excess = (kotlin.math.abs(normalized) - 0.88) / 0.12
                    sign * (0.88 + 0.12 * tanh(excess))
                } else {
                    normalized
                }
                sumSq += limited * limited
                val pcm = (limited * 32767.0).toInt().coerceIn(Short.MIN_VALUE.toInt(), Short.MAX_VALUE.toInt())
                outPcm16Le[i * 2] = (pcm and 0xFF).toByte()
                outPcm16Le[i * 2 + 1] = ((pcm ushr 8) and 0xFF).toByte()
            }
            return sqrt(sumSq / count.toDouble()).toFloat().coerceIn(0f, 1f)
        }

        /**
         * Applies software speaker volume scaling/mute to PCM16LE bytes.
         * Returns normalized RMS in [0.0, 1.0].
         */
        fun processSpeakerFrame(
            inPcm16Le: ByteArray,
            muted: Boolean,
            volume: Float,
            outPcm16Le: ByteArray
        ): Float {
            val sampleCount = inPcm16Le.size / 2
            if (muted || volume <= 0.0001f || sampleCount <= 0) {
                outPcm16Le.fill(0)
                return 0f
            }
            val clampedVol = volume.coerceIn(0f, 1.5f).toDouble()
            var sumSq = 0.0
            for (i in 0 until sampleCount) {
                val lo = inPcm16Le[i * 2].toInt() and 0xFF
                val hi = inPcm16Le[i * 2 + 1].toInt()
                val sample = (hi shl 8) or lo
                val scaled = (sample * clampedVol).toInt().coerceIn(Short.MIN_VALUE.toInt(), Short.MAX_VALUE.toInt())
                val norm = scaled.toDouble() / 32768.0
                sumSq += norm * norm
                outPcm16Le[i * 2] = (scaled and 0xFF).toByte()
                outPcm16Le[i * 2 + 1] = ((scaled ushr 8) and 0xFF).toByte()
            }
            return sqrt(sumSq / sampleCount.toDouble()).toFloat().coerceIn(0f, 1f)
        }
    }
}

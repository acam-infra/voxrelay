package tech.acam.voxrelay.audio

import android.annotation.SuppressLint
import android.content.Context
import android.media.AudioAttributes
import android.media.AudioDeviceCallback
import android.media.AudioDeviceInfo
import android.media.AudioFocusRequest
import android.media.AudioFormat
import android.media.AudioManager
import android.media.AudioRecord
import android.media.AudioTrack
import android.media.MediaRecorder
import android.media.audiofx.AcousticEchoCanceler
import android.os.Build
import android.os.Handler
import android.os.HandlerThread
import android.os.Process
import android.util.Log
import java.util.concurrent.ArrayBlockingQueue
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicReference
import kotlin.math.abs
import kotlin.math.max
import kotlin.math.pow
import kotlin.math.sqrt
import kotlin.math.tanh

/**
 * Full-duplex low-latency PCM16LE audio engine:
 * - Capture: 48 kHz mono, 5 ms (240 samples / 480 bytes), VOICE_COMMUNICATION + hardware AEC +
 *   MODE_IN_COMMUNICATION speakerphone routing when using device speakerphone, automatically
 *   bypassing to raw MIC when a wired, USB, BLE, or SCO headset is connected.
 * - Playback: 48 kHz stereo, 5 ms (240 frames / 960 bytes), AudioTrack PERFORMANCE_MODE_LOW_LATENCY.
 * - Safe ownership-tracked ArrayBlockingQueue free-buffer pool for uplink PCM frames (zero aliasing).
 * - Independent per-direction capture/playback lifecycle, AudioFocusRequest management,
 *   soft-knee tanh peak limiters, and ERROR_DEAD_OBJECT recovery.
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

    val isCaptureRunning: Boolean get() = captureRunning.get()
    val isPlaybackRunning: Boolean get() = playbackRunning.get()

    // Safe ownership-tracked free-buffer pool replacing unprotected circular array reuse.
    // Callers MUST return buffers via recycleUplinkBuffer() after network send + FEC encoding complete.
    private val uplinkBufferPool = ArrayBlockingQueue<ByteArray>(UPLINK_POOL_CAPACITY).apply {
        repeat(UPLINK_POOL_CAPACITY) {
            offer(ByteArray(micBytesPerFrame))
        }
    }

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

    @Volatile private var focusGainScale: Float = 1.0f
    @Volatile private var communicationModeActive: Boolean = false
    @Volatile private var currentRoutingFullDuplexSpeakerphone: Boolean? = null
    @Volatile private var currentFocusVoiceComm: Boolean? = null

    private var captureThread: Thread? = null
    private var playbackThread: Thread? = null

    private var audioRecord: AudioRecord? = null
    private var aec: AcousticEchoCanceler? = null
    private var audioTrack: AudioTrack? = null
    private var audioFocusRequest: AudioFocusRequest? = null

    private var callbackThread: HandlerThread? = null
    private var callbackHandler: Handler? = null

    private val onUplinkFrameRef = AtomicReference<((ByteArray, Float) -> Unit)?>(null)
    private val onHeadsetChangedRef = AtomicReference<((Boolean) -> Unit)?>(null)
    private val onAudioErrorRef = AtomicReference<(() -> Unit)?>(null)
    private val deviceCallbackRegistered = AtomicBoolean(false)

    private val audioFocusListener = AudioManager.OnAudioFocusChangeListener { focusChange ->
        when (focusChange) {
            AudioManager.AUDIOFOCUS_GAIN -> {
                focusGainScale = 1.0f
            }
            AudioManager.AUDIOFOCUS_LOSS_TRANSIENT_CAN_DUCK -> {
                focusGainScale = 0.25f
            }
            AudioManager.AUDIOFOCUS_LOSS,
            AudioManager.AUDIOFOCUS_LOSS_TRANSIENT -> {
                focusGainScale = 0f
            }
        }
    }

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

    /**
     * Returns an uplink PCM buffer back to the free-buffer pool once network send and FEC
     * encoding have finished reading it. Buffers with non-standard sizes or when the pool
     * is already full are safely discarded for GC.
     */
    fun recycleUplinkBuffer(buf: ByteArray) {
        if (buf.size == micBytesPerFrame) {
            uplinkBufferPool.offer(buf)
        }
    }

    fun setOnAudioErrorListener(listener: (() -> Unit)?) {
        onAudioErrorRef.set(listener)
    }

    private fun ensureCallbackHandler(): Handler {
        val existing = callbackHandler
        if (existing != null) return existing
        val thread = HandlerThread("VoxRelay-AudioCallback").apply {
            isDaemon = true
            start()
        }
        val handler = Handler(thread.looper)
        callbackThread = thread
        callbackHandler = handler
        return handler
    }

    fun registerDeviceMonitor(onChanged: ((Boolean) -> Unit)? = null) {
        onHeadsetChangedRef.set(onChanged)
        if (deviceCallbackRegistered.compareAndSet(false, true)) {
            val handler = ensureCallbackHandler()
            audioManager.registerAudioDeviceCallback(audioDeviceCallback, handler)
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
        try {
            callbackThread?.quitSafely()
        } catch (_: Exception) {
        }
        callbackThread = null
        callbackHandler = null
    }

    private fun refreshHeadsetState() {
        val connected = isExternalHeadsetConnected()
        val changed = connected != headsetConnected
        headsetConnected = connected
        if (changed) {
            onHeadsetChangedRef.get()?.invoke(connected)
        }
    }

    /**
     * Returns true ONLY when an AEC-safe headset (wired, USB, SCO, or BLE headset) is attached.
     * Output-only Bluetooth A2DP (e.g. Bluetooth speakers) is intentionally NOT treated as
     * an AEC-safe headset bypass.
     */
    fun isExternalHeadsetConnected(): Boolean {
        val outputs = audioManager.getDevices(AudioManager.GET_DEVICES_OUTPUTS)
        for (device in outputs) {
            val type = device.type
            if (type == AudioDeviceInfo.TYPE_WIRED_HEADSET ||
                type == AudioDeviceInfo.TYPE_WIRED_HEADPHONES ||
                type == AudioDeviceInfo.TYPE_USB_HEADSET ||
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

    /**
     * Configures AudioManager communication mode, speakerphone routing, and AudioFocus
     * for the active audio paths. Skips redundant focus/routing churn when the desired
     * mode is already active so independent per-direction toggles stay glitch-free.
     */
    fun prepareAudioSession(micActive: Boolean, speakerActive: Boolean) {
        if (!micActive && !speakerActive) {
            releaseAudioSession()
            return
        }
        val useHeadset = isExternalHeadsetConnected()
        headsetConnected = useHeadset
        val fullDuplexSpeakerphone = micActive && speakerActive && !useHeadset

        if (audioFocusRequest == null || currentFocusVoiceComm != fullDuplexSpeakerphone) {
            requestAudioFocus(useVoiceComm = fullDuplexSpeakerphone)
            currentFocusVoiceComm = fullDuplexSpeakerphone
        }
        if (currentRoutingFullDuplexSpeakerphone != fullDuplexSpeakerphone) {
            configureAudioRouting(fullDuplexSpeakerphone = fullDuplexSpeakerphone)
            currentRoutingFullDuplexSpeakerphone = fullDuplexSpeakerphone
        }
    }

    /**
     * Releases audio routing and AudioFocus when neither capture nor playback is active.
     */
    fun releaseAudioSession() {
        resetAudioRouting()
        abandonAudioFocus()
        currentRoutingFullDuplexSpeakerphone = null
        currentFocusVoiceComm = null
    }

    private fun configureAudioRouting(fullDuplexSpeakerphone: Boolean) {
        try {
            if (fullDuplexSpeakerphone) {
                audioManager.mode = AudioManager.MODE_IN_COMMUNICATION
                communicationModeActive = true
                if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
                    val speaker = audioManager.availableCommunicationDevices
                        .firstOrNull { it.type == AudioDeviceInfo.TYPE_BUILTIN_SPEAKER }
                    if (speaker != null) {
                        val routed = audioManager.setCommunicationDevice(speaker)
                        if (!routed) {
                            Log.w(TAG, "setCommunicationDevice(TYPE_BUILTIN_SPEAKER) returned false")
                        }
                    }
                } else {
                    @Suppress("DEPRECATION")
                    audioManager.isSpeakerphoneOn = true
                }
            } else {
                resetAudioRouting()
            }
        } catch (e: Exception) {
            Log.w(TAG, "Failed to configure audio routing: ${e.message}")
        }
    }

    private fun resetAudioRouting() {
        try {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
                audioManager.clearCommunicationDevice()
            } else {
                @Suppress("DEPRECATION")
                audioManager.isSpeakerphoneOn = false
            }
        } catch (e: Exception) {
            Log.w(TAG, "Failed to clear speakerphone/communication device: ${e.message}")
        }
        if (communicationModeActive || audioManager.mode == AudioManager.MODE_IN_COMMUNICATION) {
            try {
                audioManager.mode = AudioManager.MODE_NORMAL
            } catch (e: Exception) {
                Log.w(TAG, "Failed to restore MODE_NORMAL: ${e.message}")
            }
            communicationModeActive = false
        }
    }

    private fun requestAudioFocus(useVoiceComm: Boolean) {
        abandonAudioFocus()
        val attrs = AudioAttributes.Builder()
            .setUsage(
                if (useVoiceComm) AudioAttributes.USAGE_VOICE_COMMUNICATION
                else AudioAttributes.USAGE_MEDIA
            )
            .setContentType(
                if (useVoiceComm) AudioAttributes.CONTENT_TYPE_SPEECH
                else AudioAttributes.CONTENT_TYPE_MUSIC
            )
            .build()

        val handler = ensureCallbackHandler()
        val request = AudioFocusRequest.Builder(AudioManager.AUDIOFOCUS_GAIN)
            .setAudioAttributes(attrs)
            .setAcceptsDelayedFocusGain(false)
            .setWillPauseWhenDucked(false)
            .setOnAudioFocusChangeListener(audioFocusListener, handler)
            .build()

        audioFocusRequest = request
        val result = try {
            audioManager.requestAudioFocus(request)
        } catch (e: Exception) {
            Log.w(TAG, "requestAudioFocus failed: ${e.message}")
            AudioManager.AUDIOFOCUS_REQUEST_FAILED
        }
        focusGainScale = if (result == AudioManager.AUDIOFOCUS_REQUEST_GRANTED) 1.0f else 1.0f
    }

    private fun abandonAudioFocus() {
        val req = audioFocusRequest
        audioFocusRequest = null
        if (req != null) {
            try {
                audioManager.abandonAudioFocusRequest(req)
            } catch (_: Exception) {
            }
        }
        focusGainScale = 1.0f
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
                    if (read == AudioRecord.ERROR_DEAD_OBJECT) {
                        Log.e(TAG, "AudioRecord ERROR_DEAD_OBJECT; stopping capture for recovery")
                        captureRunning.set(false)
                        onAudioErrorRef.get()?.invoke()
                        break
                    }
                    if (read < 0) {
                        Log.w(TAG, "AudioRecord.read error: $read")
                        try {
                            Thread.sleep(10L)
                        } catch (_: InterruptedException) {
                            break
                        }
                    }
                    continue
                }
                // Lease an exclusively owned buffer from the free-buffer pool (or allocate safely if pool is empty).
                // Ownership transfers to the uplink callback, which recycles it after send + FEC finish.
                val outBytes = if (read == micSamplesPerFrame) {
                    uplinkBufferPool.poll() ?: ByteArray(micBytesPerFrame)
                } else {
                    ByteArray(read * 2)
                }
                val rms = processMicFrame(
                    samples = shortBuf,
                    count = read,
                    muted = micMuted,
                    gainDb = micGainDb,
                    outPcm16Le = outBytes
                )
                uplinkRms = rms
                val callback = onUplinkFrameRef.get()
                if (callback != null) {
                    callback.invoke(outBytes, rms)
                } else {
                    recycleUplinkBuffer(outBytes)
                }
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
            // Reusable scratch buffer eliminates per-frame ByteArray allocation (200 fps).
            var scaledScratch = ByteArray(speakerBytesPerFrame)
            while (playbackRunning.get()) {
                val rawFrame = provideDownlinkFrame()
                val frameLen = rawFrame.size
                if (scaledScratch.size < frameLen) {
                    scaledScratch = ByteArray(frameLen)
                }
                val effectiveVolume = speakerVolume * focusGainScale
                val rms = processSpeakerFrame(
                    inPcm16Le = rawFrame,
                    muted = speakerMuted || focusGainScale <= 0.0001f,
                    volume = effectiveVolume,
                    outPcm16Le = scaledScratch,
                    byteCount = frameLen
                )
                downlinkRms = rms
                val written = track.write(scaledScratch, 0, frameLen, AudioTrack.WRITE_BLOCKING)
                if (written < 0) {
                    if (written == AudioTrack.ERROR_DEAD_OBJECT) {
                        Log.e(TAG, "AudioTrack ERROR_DEAD_OBJECT; stopping playback for recovery")
                        playbackRunning.set(false)
                        onAudioErrorRef.get()?.invoke()
                        break
                    }
                    Log.w(TAG, "AudioTrack.write error: $written")
                    try {
                        Thread.sleep(10L)
                    } catch (_: InterruptedException) {
                        break
                    }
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
        releaseAudioSession()
    }

    fun release() {
        onAudioErrorRef.set(null)
        stopAll()
        unregisterDeviceMonitor()
    }

    companion object {
        private const val TAG = "FullDuplexAudioEngine"
        private const val UPLINK_POOL_CAPACITY = 16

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
                outPcm16Le.fill(0, 0, minOf(count * 2, outPcm16Le.size))
                return 0f
            }
            val linearGain = 10.0.pow(gainDb.toDouble() / 20.0)
            var sumSq = 0.0
            for (i in 0 until count) {
                val normalized = (samples[i].toDouble() / 32768.0) * linearGain
                // Soft-knee peak limiter above 0.88 to prevent harsh digital clipping.
                val limited = if (normalized > 0.88 || normalized < -0.88) {
                    val sign = if (normalized >= 0.0) 1.0 else -1.0
                    val excess = (abs(normalized) - 0.88) / 0.12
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
         * Uses soft-knee tanh peak limiting when [volume] > 1.0f to prevent harsh digital clipping.
         * Returns normalized RMS in [0.0, 1.0].
         */
        fun processSpeakerFrame(
            inPcm16Le: ByteArray,
            muted: Boolean,
            volume: Float,
            outPcm16Le: ByteArray,
            byteCount: Int = inPcm16Le.size
        ): Float {
            val safeBytes = minOf(byteCount, inPcm16Le.size, outPcm16Le.size)
            val sampleCount = safeBytes / 2
            if (muted || volume <= 0.0001f || sampleCount <= 0) {
                outPcm16Le.fill(0, 0, safeBytes)
                return 0f
            }
            val clampedVol = volume.coerceIn(0f, 1.5f).toDouble()
            val applyLimiter = clampedVol > 1.0
            var sumSq = 0.0
            for (i in 0 until sampleCount) {
                val lo = inPcm16Le[i * 2].toInt() and 0xFF
                val hi = inPcm16Le[i * 2 + 1].toInt()
                val sample = (hi shl 8) or lo
                val normalized = (sample.toDouble() / 32768.0) * clampedVol
                val limited = if (applyLimiter && (normalized > 0.88 || normalized < -0.88)) {
                    val sign = if (normalized >= 0.0) 1.0 else -1.0
                    val excess = (abs(normalized) - 0.88) / 0.12
                    sign * (0.88 + 0.12 * tanh(excess))
                } else {
                    normalized.coerceIn(-1.0, 1.0)
                }
                sumSq += limited * limited
                val pcm = (limited * 32767.0).toInt().coerceIn(Short.MIN_VALUE.toInt(), Short.MAX_VALUE.toInt())
                outPcm16Le[i * 2] = (pcm and 0xFF).toByte()
                outPcm16Le[i * 2 + 1] = ((pcm ushr 8) and 0xFF).toByte()
            }
            return sqrt(sumSq / sampleCount.toDouble()).toFloat().coerceIn(0f, 1f)
        }
    }
}

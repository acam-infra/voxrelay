package tech.acam.voxrelay.service

import android.Manifest
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.content.pm.ServiceInfo
import android.net.wifi.WifiManager
import android.os.Build
import android.os.IBinder
import android.os.PowerManager
import android.os.SystemClock
import android.util.Log
import androidx.core.app.NotificationCompat
import androidx.core.app.ServiceCompat
import androidx.core.content.ContextCompat
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.asCoroutineDispatcher
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.isActive
import kotlin.coroutines.coroutineContext
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import tech.acam.voxrelay.R
import tech.acam.voxrelay.audio.FullDuplexAudioEngine
import tech.acam.voxrelay.protocol.AudioPacket
import tech.acam.voxrelay.protocol.ControlFrame
import tech.acam.voxrelay.protocol.ControlPayload
import tech.acam.voxrelay.protocol.FecEncoder
import tech.acam.voxrelay.protocol.HelloAckPayload
import tech.acam.voxrelay.protocol.HelloPayload
import tech.acam.voxrelay.protocol.JitterBuffer
import tech.acam.voxrelay.protocol.PingPongPayload
import tech.acam.voxrelay.protocol.StatsPayload
import tech.acam.voxrelay.protocol.TcpFrame
import tech.acam.voxrelay.protocol.TcpStreamMux
import tech.acam.voxrelay.protocol.UdpAudioSocket
import tech.acam.voxrelay.protocol.WireConstants
import tech.acam.voxrelay.ui.MainActivity
import java.io.IOException
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.Socket
import java.util.concurrent.ArrayBlockingQueue
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicLong

enum class ConnectionMode {
    WIFI_UDP,
    USB_TCP
}

enum class ConnectionStatus {
    DISCONNECTED,
    CONNECTING,
    CONNECTED,
    RECONNECTING
}

/**
 * Low-frequency control and connection state for Compose UI.
 * Kept separate from 20 Hz [TelemetryState] so meters/stats never trigger full-screen recomposition.
 */
data class RelayUiState(
    val status: ConnectionStatus = ConnectionStatus.DISCONNECTED,
    val mode: ConnectionMode = ConnectionMode.WIFI_UDP,
    val wifiHost: String = "192.168.1.100",
    val tcpPort: Int = WireConstants.DEFAULT_TCP_PORT,
    val serverName: String = "",
    val sessionId: Long = 0L,
    val micEnabled: Boolean = true,
    val speakerEnabled: Boolean = true,
    val micMuted: Boolean = false,
    val speakerMuted: Boolean = false,
    val micGainDb: Float = 0f,
    val speakerVolume: Float = 1.0f,
    val headsetConnected: Boolean = false,
    val aecActive: Boolean = false,
    val lastError: String? = null
) {
    val activeHost: String
        get() = if (mode == ConnectionMode.USB_TCP) "127.0.0.1" else wifiHost
}

/**
 * High-frequency (20 Hz) meter and network telemetry state.
 * Collected ONLY inside leaf meter and telemetry composables.
 */
data class TelemetryState(
    val uplinkRms: Float = 0f,
    val downlinkRms: Float = 0f,
    val rttMs: Double = 0.0,
    val uplinkLossPct: Double = 0.0,
    val uplinkJitterMs: Double = 0.0,
    val downlinkLossPct: Double = 0.0,
    val downlinkJitterMs: Double = 0.0,
    val jitterTargetMs: Int = 25
)

class VoxRelayService : Service() {

    private val serviceScope = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    // Single-threaded dispatcher serializing all stopSession / reconfigureAudioPaths calls off Main Thread.
    private val audioControlExecutor = Executors.newSingleThreadExecutor { r ->
        Thread(r, "VoxRelay-AudioControl").apply { isDaemon = true }
    }
    private val audioControlDispatcher = audioControlExecutor.asCoroutineDispatcher()

    private lateinit var audioEngine: FullDuplexAudioEngine
    private val jitterBuffer = JitterBuffer()

    // Bounded drop-oldest queue decoupling real-time AudioCapture from blocking network I/O & FEC.
    private val uplinkQueue = ArrayBlockingQueue<ByteArray>(UPLINK_QUEUE_CAPACITY)

    private val controlSeq = AtomicLong(1L)
    private val uplinkSeq = AtomicLong(0L)
    private val wantConnected = AtomicBoolean(false)
    private val lastPongElapsedMs = AtomicLong(0L)

    private var connectionJob: Job? = null
    private var uiMeterJob: Job? = null

    @Volatile private var activeMux: TcpStreamMux? = null
    @Volatile private var activeSocket: Socket? = null
    @Volatile private var activeUdpSocket: UdpAudioSocket? = null
    @Volatile private var activeServerAddr: InetAddress? = null
    @Volatile private var activeServerUdpPort: Int = WireConstants.DEFAULT_UDP_PORT
    @Volatile private var activeTransport: String = WireConstants.TRANSPORT_UDP
    @Volatile private var activeSessionId: Long = 0L

    private var wakeLock: PowerManager.WakeLock? = null
    private var wifiLock: WifiManager.WifiLock? = null

    override fun onCreate() {
        super.onCreate()
        instance = this
        createNotificationChannel()
        audioEngine = FullDuplexAudioEngine(this)
        audioEngine.setOnAudioErrorListener {
            if (wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
                Log.w(TAG, "Audio engine reported dead object; scheduling recovery")
                scheduleReconfigureAudioPaths()
            }
        }
        audioEngine.registerDeviceMonitor { headset ->
            _uiState.update { it.copy(headsetConnected = headset) }
            if (wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
                scheduleReconfigureAudioPaths()
            }
        }
        _uiState.update { it.copy(headsetConnected = audioEngine.headsetConnected) }
    }

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        when (intent?.action) {
            ACTION_CONNECT -> {
                val modeName = intent.getStringExtra(EXTRA_MODE) ?: ConnectionMode.WIFI_UDP.name
                val mode = runCatching { ConnectionMode.valueOf(modeName) }.getOrDefault(ConnectionMode.WIFI_UDP)
                val host = intent.getStringExtra(EXTRA_HOST)
                    ?: if (mode == ConnectionMode.USB_TCP) "127.0.0.1" else _uiState.value.wifiHost
                val port = intent.getIntExtra(EXTRA_PORT, WireConstants.DEFAULT_TCP_PORT)
                startSession(mode, host, port)
            }

            ACTION_DISCONNECT -> {
                stopSession(stopService = true)
            }

            ACTION_TOGGLE_MIC_MUTE -> {
                val nextMuted = !_uiState.value.micMuted
                updateMicMuted(nextMuted)
            }
        }
        return START_NOT_STICKY
    }

    override fun onDestroy() {
        wantConnected.set(false)
        connectionJob?.cancel()
        connectionJob = null
        uiMeterJob?.cancel()
        uiMeterJob = null
        closeTransport()
        audioEngine.release()
        jitterBuffer.reset()
        uplinkQueue.clear()
        releaseWifiLock()
        releaseWakeLock()
        serviceScope.cancel()
        audioControlExecutor.shutdownNow()
        if (instance === this) {
            instance = null
        }
        super.onDestroy()
    }

    fun startSession(mode: ConnectionMode, host: String, tcpPort: Int) {
        val trimmedHost = host.trim()
        val targetHost = if (mode == ConnectionMode.USB_TCP) "127.0.0.1" else trimmedHost.ifBlank { _uiState.value.wifiHost }
        val targetPort = tcpPort.coerceIn(1, 65535)

        _uiState.update {
            it.copy(
                mode = mode,
                wifiHost = if (mode == ConnectionMode.WIFI_UDP && trimmedHost.isNotBlank()) trimmedHost else it.wifiHost,
                tcpPort = targetPort,
                status = ConnectionStatus.CONNECTING,
                lastError = null
            )
        }

        startForegroundSafely()
        acquireWakeLock()

        wantConnected.set(true)
        connectionJob?.cancel()
        connectionJob = serviceScope.launch {
            runConnectionLoop(mode, targetHost, targetPort)
        }

        startMeterTicker()
    }

    /**
     * Serializes session teardown off the Main Thread to avoid ANRs and races with
     * [reconfigureAudioPathsSerialized] and [runConnectionLoop].
     */
    fun stopSession(stopService: Boolean) {
        wantConnected.set(false)
        connectionJob?.cancel()
        connectionJob = null
        uiMeterJob?.cancel()
        uiMeterJob = null

        _uiState.update {
            it.copy(
                status = ConnectionStatus.DISCONNECTED,
                sessionId = 0L,
                serverName = "",
                aecActive = false
            )
        }
        _telemetryState.value = TelemetryState()

        serviceScope.launch(NonCancellable + audioControlDispatcher) {
            closeTransport()
            audioEngine.stopAll()
            jitterBuffer.reset()
            uplinkQueue.clear()
            releaseWifiLock()
            releaseWakeLock()

            if (stopService && !wantConnected.get()) {
                try {
                    ServiceCompat.stopForeground(this@VoxRelayService, ServiceCompat.STOP_FOREGROUND_REMOVE)
                } catch (_: Exception) {
                }
                stopSelf()
            }
        }
    }

    fun updateMicEnabled(enabled: Boolean) {
        _uiState.update { it.copy(micEnabled = enabled) }
        if (wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
            scheduleReconfigureAudioPaths()
            sendControlStateAsync()
        }
        updateNotification()
    }

    fun updateSpeakerEnabled(enabled: Boolean) {
        _uiState.update { it.copy(speakerEnabled = enabled) }
        if (wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
            scheduleReconfigureAudioPaths()
            sendControlStateAsync()
        }
        updateNotification()
    }

    fun updateMicMuted(muted: Boolean) {
        audioEngine.micMuted = muted
        _uiState.update { it.copy(micMuted = muted) }
        if (wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
            sendControlStateAsync()
        }
        updateNotification()
    }

    fun updateSpeakerMuted(muted: Boolean) {
        audioEngine.speakerMuted = muted
        _uiState.update { it.copy(speakerMuted = muted) }
        if (wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
            sendControlStateAsync()
        }
    }

    fun updateMicGainDb(gainDb: Float, sendControl: Boolean = true) {
        val clamped = gainDb.coerceIn(-12f, 18f)
        audioEngine.micGainDb = clamped
        _uiState.update { it.copy(micGainDb = clamped) }
        if (sendControl && wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
            sendControlStateAsync()
        }
    }

    fun updateSpeakerVolume(volume: Float, sendControl: Boolean = true) {
        val clamped = volume.coerceIn(0f, 1.5f)
        audioEngine.speakerVolume = clamped
        _uiState.update { it.copy(speakerVolume = clamped) }
        if (sendControl && wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
            sendControlStateAsync()
        }
    }

    fun notifyAudioPermissionGranted() {
        if (wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED && _uiState.value.micEnabled) {
            scheduleReconfigureAudioPaths()
        }
    }

    private suspend fun runConnectionLoop(mode: ConnectionMode, host: String, tcpPort: Int) {
        var backoffMs = 1000L
        while (wantConnected.get() && coroutineContext.isActive) {
            try {
                runSingleConnection(mode, host, tcpPort)
                backoffMs = 1000L
            } catch (e: Exception) {
                if (!wantConnected.get()) break
                Log.w(TAG, "Connection dropped: ${e.message}")
                _uiState.update {
                    it.copy(
                        status = ConnectionStatus.RECONNECTING,
                        lastError = e.message ?: "Connection lost"
                    )
                }
                updateNotification()
            } finally {
                withContext(NonCancellable + audioControlDispatcher) {
                    audioEngine.stopAll()
                    closeTransport()
                    releaseWifiLock()
                    uplinkQueue.clear()
                }
            }

            if (!wantConnected.get()) break
            _uiState.update { it.copy(status = ConnectionStatus.RECONNECTING) }
            updateNotification()
            delay(backoffMs)
            backoffMs = (backoffMs * 2L).coerceAtMost(5000L)
        }
    }

    private suspend fun runSingleConnection(mode: ConnectionMode, host: String, tcpPort: Int) {
        _uiState.update {
            it.copy(
                status = if (it.status == ConnectionStatus.RECONNECTING) {
                    ConnectionStatus.RECONNECTING
                } else {
                    ConnectionStatus.CONNECTING
                },
                lastError = null
            )
        }
        updateNotification()

        val socket = Socket()
        socket.tcpNoDelay = true
        socket.keepAlive = true
        socket.connect(InetSocketAddress(host, tcpPort), 5000)
        activeSocket = socket

        val mux = TcpStreamMux(socket.getInputStream(), socket.getOutputStream())
        activeMux = mux

        val requestedTransport = if (mode == ConnectionMode.USB_TCP) {
            WireConstants.TRANSPORT_TCP
        } else {
            WireConstants.TRANSPORT_UDP
        }

        val udpSocket = if (requestedTransport == WireConstants.TRANSPORT_UDP) {
            openUdpSocketPreferred()
        } else {
            null
        }
        activeUdpSocket = udpSocket

        val state = _uiState.value
        val hello = HelloPayload(
            deviceName = "${Build.MANUFACTURER} ${Build.MODEL}".trim(),
            clientVersion = WireConstants.CLIENT_VERSION,
            micEnabled = state.micEnabled,
            speakerEnabled = state.speakerEnabled,
            sampleRate = WireConstants.DEFAULT_SAMPLE_RATE,
            micChannels = WireConstants.DEFAULT_MIC_CHANNELS,
            speakerChannels = WireConstants.DEFAULT_SPEAKER_CHANNELS,
            frameMs = WireConstants.DEFAULT_FRAME_MS,
            transport = requestedTransport,
            udpPort = udpSocket?.boundPort ?: WireConstants.DEFAULT_UDP_PORT
        )

        mux.writeControl(
            ControlFrame(
                type = WireConstants.TYPE_HELLO,
                seq = controlSeq.getAndIncrement(),
                tsUs = nowEpochUs(),
                payload = hello.toJson()
            )
        )

        val ackFrame = mux.readFrame() as? TcpFrame.Control
            ?: throw IOException("Expected hello_ack control frame")
        if (ackFrame.frame.type != WireConstants.TYPE_HELLO_ACK) {
            throw IOException("Unexpected handshake frame: ${ackFrame.frame.type}")
        }
        val ack = HelloAckPayload.fromJson(ackFrame.frame.payload)
        if (!ack.accepted) {
            throw IOException("Server rejected session")
        }

        activeSessionId = ack.sessionId
        activeTransport = ack.transport
        activeServerAddr = InetAddress.getByName(host)
        activeServerUdpPort = ack.udpPort

        // Acquire WifiLock ONLY during active WIFI_UDP streaming; release immediately in USB/TCP mode.
        if (activeTransport == WireConstants.TRANSPORT_UDP && mode == ConnectionMode.WIFI_UDP) {
            acquireWifiLock()
        } else {
            releaseWifiLock()
        }

        jitterBuffer.reset()
        uplinkQueue.clear()
        uplinkSeq.set(0L)
        lastPongElapsedMs.set(SystemClock.elapsedRealtime())

        _uiState.update {
            it.copy(
                status = ConnectionStatus.CONNECTED,
                sessionId = ack.sessionId,
                serverName = ack.serverName,
                lastError = null
            )
        }
        updateNotification()

        // Send initial control state.
        sendControlStateLocked(mux)

        // Configure audio paths serialized on audioControlDispatcher.
        withContext(audioControlDispatcher) {
            reconfigureAudioPathsSerialized()
        }

        val pingJob = serviceScope.launch {
            runPingAndStatsLoop(mux)
        }
        val uplinkSenderJob = serviceScope.launch {
            runUplinkSenderLoop(mux, udpSocket)
        }
        val udpRxJob = if (activeTransport == WireConstants.TRANSPORT_UDP && udpSocket != null) {
            serviceScope.launch {
                runUdpReceiveLoop(udpSocket)
            }
        } else {
            null
        }
        val udpKeepaliveJob = if (activeTransport == WireConstants.TRANSPORT_UDP && udpSocket != null) {
            serviceScope.launch {
                runUdpPunchAndKeepaliveLoop(udpSocket)
            }
        } else {
            null
        }

        try {
            while (wantConnected.get() && coroutineContext.isActive) {
                val frame = mux.readFrame() ?: throw IOException("Server closed TCP stream")
                when (frame) {
                    is TcpFrame.Control -> handleControlFrame(frame.frame)
                    is TcpFrame.Audio -> handleDownlinkPacket(frame.packet)
                }
            }
        } finally {
            pingJob.cancel()
            uplinkSenderJob.cancel()
            udpRxJob?.cancel()
            udpKeepaliveJob?.cancel()
            releaseWifiLock()
        }
    }

    private fun openUdpSocketPreferred(): UdpAudioSocket {
        return try {
            UdpAudioSocket(localPort = WireConstants.DEFAULT_UDP_PORT, soTimeoutMs = 250)
        } catch (_: Exception) {
            UdpAudioSocket(localPort = 0, soTimeoutMs = 250)
        }
    }

    private fun sendUdpRegistrationProbe(udpSocket: UdpAudioSocket) {
        val addr = activeServerAddr ?: return
        val probe = AudioPacket(
            flags = 0,
            channels = WireConstants.DEFAULT_MIC_CHANNELS,
            sessionId = activeSessionId,
            seq = 0L,
            timestampUs = nowEpochUs(),
            payload = ByteArray(0)
        )
        runCatching {
            udpSocket.send(probe, addr, activeServerUdpPort)
        }
    }

    /**
     * Sends 3 spaced UDP punch probes on connect for reliable NAT/endpoint registration,
     * followed by a 3 s zero-byte UDP keepalive whenever mic uplink is disabled.
     */
    private suspend fun runUdpPunchAndKeepaliveLoop(udpSocket: UdpAudioSocket) {
        repeat(UDP_PUNCH_PROBE_COUNT) { idx ->
            if (!wantConnected.get() || udpSocket.socket.isClosed) return
            sendUdpRegistrationProbe(udpSocket)
            if (idx < UDP_PUNCH_PROBE_COUNT - 1) {
                delay(UDP_PUNCH_PROBE_INTERVAL_MS)
            }
        }

        while (wantConnected.get() && coroutineContext.isActive && !udpSocket.socket.isClosed) {
            delay(UDP_KEEPALIVE_INTERVAL_MS)
            if (!_uiState.value.micEnabled && activeTransport == WireConstants.TRANSPORT_UDP) {
                sendUdpRegistrationProbe(udpSocket)
            }
        }
    }

    /**
     * Dedicated uplink sender coroutine that exclusively owns [FecEncoder] and drains
     * [uplinkQueue] off the real-time AudioCapture thread.
     */
    private suspend fun runUplinkSenderLoop(mux: TcpStreamMux, udpSocket: UdpAudioSocket?) {
        val fecEncoder = FecEncoder()
        var consecutiveUdpErrors = 0

        while (wantConnected.get() && coroutineContext.isActive) {
            val pcm16Le = try {
                uplinkQueue.poll(100L, TimeUnit.MILLISECONDS)
            } catch (_: InterruptedException) {
                break
            } ?: continue

            val seq = uplinkSeq.getAndIncrement() and 0xFFFFFFFFL
            val tsUs = nowEpochUs()
            val packet = AudioPacket(
                flags = 0, // Uplink, non-FEC, PCM16LE
                channels = WireConstants.DEFAULT_MIC_CHANNELS,
                sessionId = activeSessionId,
                seq = seq,
                timestampUs = tsUs,
                payload = pcm16Le
            )

            if (activeTransport == WireConstants.TRANSPORT_TCP) {
                try {
                    mux.writeAudio(packet)
                } catch (e: Exception) {
                    Log.w(TAG, "TCP uplink audio write failed: ${e.message}")
                    closeActiveSocket()
                    break
                }
            } else {
                val udp = udpSocket ?: continue
                val addr = activeServerAddr ?: continue
                try {
                    udp.send(packet, addr, activeServerUdpPort)
                    val fecBlock = fecEncoder.addPacket(seq, pcm16Le)
                    if (fecBlock != null) {
                        val fecPacket = AudioPacket(
                            flags = WireConstants.FLAG_IS_FEC,
                            channels = WireConstants.DEFAULT_MIC_CHANNELS,
                            sessionId = activeSessionId,
                            seq = fecBlock.baseSeq,
                            timestampUs = tsUs,
                            payload = fecBlock.fecPayload
                        )
                        udp.send(fecPacket, addr, activeServerUdpPort)
                    }
                    consecutiveUdpErrors = 0
                } catch (e: Exception) {
                    if (!wantConnected.get() || udp.socket.isClosed) break
                    consecutiveUdpErrors++
                    val backoffMs = (consecutiveUdpErrors * 50L).coerceAtMost(500L)
                    if (consecutiveUdpErrors == 1 || consecutiveUdpErrors % 10 == 0) {
                        Log.w(TAG, "UDP uplink send error (#$consecutiveUdpErrors): ${e.message}")
                    }
                    delay(backoffMs)
                }
            }
        }
    }

    private suspend fun runPingAndStatsLoop(mux: TcpStreamMux) {
        var tick = 0
        while (wantConnected.get() && coroutineContext.isActive) {
            delay(500L)

            val sinceLastPongMs = SystemClock.elapsedRealtime() - lastPongElapsedMs.get()
            if (sinceLastPongMs > PONG_TIMEOUT_MS) {
                Log.w(TAG, "Pong timeout (${sinceLastPongMs}ms > ${PONG_TIMEOUT_MS}ms); closing socket")
                closeActiveSocket()
                break
            }

            try {
                val pingPayload = PingPongPayload(clientTsUs = nowMonotonicUs(), serverTsUs = 0L)
                mux.writeControl(
                    ControlFrame(
                        type = WireConstants.TYPE_PING,
                        seq = controlSeq.getAndIncrement(),
                        tsUs = nowEpochUs(),
                        payload = pingPayload.toJson()
                    )
                )

                tick++
                if (tick % 2 == 0) {
                    val jb = jitterBuffer.getStats()
                    val t = _telemetryState.value
                    val stats = StatsPayload(
                        rttMs = t.rttMs,
                        uplinkLossPct = t.uplinkLossPct,
                        uplinkJitterMs = t.uplinkJitterMs,
                        downlinkLossPct = jb.lossPct,
                        uplinkRms = audioEngine.uplinkRms.toDouble(),
                        downlinkRms = audioEngine.downlinkRms.toDouble()
                    )
                    mux.writeControl(
                        ControlFrame(
                            type = WireConstants.TYPE_STATS,
                            seq = controlSeq.getAndIncrement(),
                            tsUs = nowEpochUs(),
                            payload = stats.toJson()
                        )
                    )
                }
            } catch (e: Exception) {
                Log.w(TAG, "Ping/stats send failed: ${e.message}")
                closeActiveSocket()
                break
            }
        }
    }

    private suspend fun runUdpReceiveLoop(udpSocket: UdpAudioSocket) {
        val buf = ByteArray(WireConstants.AUDIO_HEADER_SIZE + WireConstants.MAX_AUDIO_PAYLOAD_LEN)
        var consecutiveErrors = 0
        while (wantConnected.get() && coroutineContext.isActive && !udpSocket.socket.isClosed) {
            try {
                val packet = udpSocket.receive(buf)
                consecutiveErrors = 0
                if (packet != null) {
                    handleDownlinkPacket(packet)
                }
            } catch (e: Exception) {
                if (!wantConnected.get() || udpSocket.socket.isClosed) break
                consecutiveErrors++
                val backoffMs = (consecutiveErrors * 50L).coerceAtMost(500L)
                if (consecutiveErrors == 1 || consecutiveErrors % 10 == 0) {
                    Log.w(TAG, "UDP receive error (#$consecutiveErrors): ${e.message}")
                }
                delay(backoffMs)
            }
        }
    }

    private fun handleControlFrame(frame: ControlFrame) {
        when (frame.type) {
            WireConstants.TYPE_PONG -> {
                lastPongElapsedMs.set(SystemClock.elapsedRealtime())
                val pong = PingPongPayload.fromJson(frame.payload)
                if (pong.clientTsUs > 0L) {
                    val rttMs = ((nowMonotonicUs() - pong.clientTsUs).coerceAtLeast(0L)) / 1000.0
                    _telemetryState.update { it.copy(rttMs = rttMs) }
                }
            }

            WireConstants.TYPE_PING -> {
                val ping = PingPongPayload.fromJson(frame.payload)
                val pong = PingPongPayload(clientTsUs = ping.clientTsUs, serverTsUs = nowEpochUs())
                val mux = activeMux ?: return
                serviceScope.launch {
                    try {
                        mux.writeControl(
                            ControlFrame(
                                type = WireConstants.TYPE_PONG,
                                seq = controlSeq.getAndIncrement(),
                                tsUs = nowEpochUs(),
                                payload = pong.toJson()
                            )
                        )
                    } catch (e: Exception) {
                        Log.w(TAG, "Pong reply failed: ${e.message}")
                        closeActiveSocket()
                    }
                }
            }

            WireConstants.TYPE_STATS -> {
                val stats = StatsPayload.fromJson(frame.payload)
                _telemetryState.update {
                    it.copy(
                        uplinkLossPct = stats.uplinkLossPct,
                        uplinkJitterMs = stats.uplinkJitterMs
                    )
                }
            }

            WireConstants.TYPE_CONTROL -> {
                val ctrl = ControlPayload.fromJson(frame.payload)
                audioEngine.micMuted = ctrl.micMuted
                audioEngine.speakerMuted = ctrl.speakerMuted
                audioEngine.micGainDb = ctrl.micGainDb.toFloat().coerceIn(-12f, 18f)
                audioEngine.speakerVolume = ctrl.speakerVolume.toFloat().coerceIn(0f, 1.5f)
                val prev = _uiState.value
                val pathsChanged = prev.micEnabled != ctrl.micEnabled || prev.speakerEnabled != ctrl.speakerEnabled
                _uiState.update {
                    it.copy(
                        micEnabled = ctrl.micEnabled,
                        speakerEnabled = ctrl.speakerEnabled,
                        micMuted = ctrl.micMuted,
                        speakerMuted = ctrl.speakerMuted,
                        micGainDb = audioEngine.micGainDb,
                        speakerVolume = audioEngine.speakerVolume
                    )
                }
                if (pathsChanged) {
                    scheduleReconfigureAudioPaths()
                }
                updateNotification()
            }
        }
    }

    private fun handleDownlinkPacket(packet: AudioPacket) {
        if (!packet.isDownlink) return
        if (packet.isOpus) return
        if (packet.channels !in 1..2) return
        if (!packet.isFec && packet.payload.isEmpty()) return
        if (activeSessionId != 0L && packet.sessionId != 0L && packet.sessionId != activeSessionId) {
            return
        }
        if (!_uiState.value.speakerEnabled) return
        jitterBuffer.pushPacket(packet)
    }

    private fun scheduleReconfigureAudioPaths() {
        serviceScope.launch(audioControlDispatcher) {
            reconfigureAudioPathsSerialized()
        }
    }

    /**
     * Must ONLY be called on [audioControlDispatcher].
     */
    private fun reconfigureAudioPathsSerialized() {
        if (!wantConnected.get() || _uiState.value.status != ConnectionStatus.CONNECTED) {
            return
        }
        val state = _uiState.value
        audioEngine.micMuted = state.micMuted
        audioEngine.speakerMuted = state.speakerMuted
        audioEngine.micGainDb = state.micGainDb
        audioEngine.speakerVolume = state.speakerVolume

        audioEngine.stopAll()
        uplinkQueue.clear()

        val canCapture = state.micEnabled && hasRecordAudioPermission()
        val canPlayback = state.speakerEnabled

        if (canCapture || canPlayback) {
            audioEngine.prepareAudioSession(micActive = canCapture, speakerActive = canPlayback)
        }

        if (canPlayback) {
            jitterBuffer.reset()
            audioEngine.startPlayback(micActive = canCapture) {
                jitterBuffer.popFrame()
            }
        }

        if (canCapture) {
            audioEngine.startCapture(speakerActive = canPlayback) { pcmBytes, _ ->
                // Non-blocking drop-oldest enqueue; real-time capture thread never blocks on I/O.
                while (!uplinkQueue.offer(pcmBytes)) {
                    uplinkQueue.poll()
                }
            }
        }

        _uiState.update {
            it.copy(
                headsetConnected = audioEngine.headsetConnected,
                aecActive = audioEngine.aecActive
            )
        }
    }

    private fun sendControlStateAsync() {
        val mux = activeMux ?: return
        serviceScope.launch {
            try {
                sendControlStateLocked(mux)
            } catch (e: Exception) {
                Log.w(TAG, "Control state send failed: ${e.message}")
                closeActiveSocket()
            }
        }
    }

    private fun sendControlStateLocked(mux: TcpStreamMux) {
        val s = _uiState.value
        val payload = ControlPayload(
            micEnabled = s.micEnabled,
            speakerEnabled = s.speakerEnabled,
            micMuted = s.micMuted,
            speakerMuted = s.speakerMuted,
            micGainDb = s.micGainDb.toDouble(),
            speakerVolume = s.speakerVolume.toDouble()
        )
        mux.writeControl(
            ControlFrame(
                type = WireConstants.TYPE_CONTROL,
                seq = controlSeq.getAndIncrement(),
                tsUs = nowEpochUs(),
                payload = payload.toJson()
            )
        )
    }

    private fun startMeterTicker() {
        uiMeterJob?.cancel()
        uiMeterJob = serviceScope.launch {
            while (isActive) {
                delay(50L)
                val jb = jitterBuffer.getStats()
                _telemetryState.update {
                    it.copy(
                        uplinkRms = audioEngine.uplinkRms,
                        downlinkRms = audioEngine.downlinkRms,
                        downlinkLossPct = jb.lossPct,
                        downlinkJitterMs = jb.jitterMs,
                        jitterTargetMs = jb.targetDelayMs
                    )
                }
                val currentUi = _uiState.value
                val headset = audioEngine.headsetConnected
                val aec = audioEngine.aecActive
                if (currentUi.headsetConnected != headset || currentUi.aecActive != aec) {
                    _uiState.update {
                        it.copy(
                            headsetConnected = headset,
                            aecActive = aec
                        )
                    }
                }
            }
        }
    }

    private fun closeActiveSocket() {
        try {
            activeSocket?.close()
        } catch (_: Exception) {
        }
    }

    private fun closeTransport() {
        activeMux = null
        closeActiveSocket()
        activeSocket = null
        try {
            activeUdpSocket?.close()
        } catch (_: Exception) {
        }
        activeUdpSocket = null
    }

    private fun startForegroundSafely() {
        val notification = buildNotification()
        val fgsType = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            var type = ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PLAYBACK
            if (hasRecordAudioPermission()) {
                type = type or ServiceInfo.FOREGROUND_SERVICE_TYPE_MICROPHONE
            }
            type
        } else {
            0
        }
        try {
            ServiceCompat.startForeground(this, NOTIFICATION_ID, notification, fgsType)
        } catch (e: Exception) {
            Log.e(TAG, "Failed to start foreground service: ${e.message}", e)
            _uiState.update { it.copy(lastError = "Unable to start foreground audio service: ${e.message}") }
        }
    }

    private fun updateNotification() {
        if (!wantConnected.get()) return
        try {
            val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
            nm.notify(NOTIFICATION_ID, buildNotification())
        } catch (_: Exception) {
        }
    }

    private fun buildNotification(): Notification {
        val s = _uiState.value
        val t = _telemetryState.value
        val openIntent = PendingIntent.getActivity(
            this,
            0,
            Intent(this, MainActivity::class.java).apply {
                flags = Intent.FLAG_ACTIVITY_SINGLE_TOP
            },
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )

        val muteIntent = PendingIntent.getService(
            this,
            1,
            Intent(this, VoxRelayService::class.java).apply { action = ACTION_TOGGLE_MIC_MUTE },
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )

        val disconnectIntent = PendingIntent.getService(
            this,
            2,
            Intent(this, VoxRelayService::class.java).apply { action = ACTION_DISCONNECT },
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )

        val hostLabel = s.activeHost
        val statusTitle = when (s.status) {
            ConnectionStatus.CONNECTED -> "Connected to ${s.serverName.ifBlank { hostLabel }}"
            ConnectionStatus.CONNECTING -> "Connecting to $hostLabel..."
            ConnectionStatus.RECONNECTING -> "Reconnecting to $hostLabel..."
            ConnectionStatus.DISCONNECTED -> "VoxRelay Idle"
        }

        val transportLabel = if (s.mode == ConnectionMode.USB_TCP) "USB TCP" else "Wi-Fi UDP"
        val micLabel = when {
            !s.micEnabled -> "Mic Off"
            s.micMuted -> "Mic Muted"
            else -> "Mic Live"
        }
        val spkLabel = if (s.speakerEnabled && !s.speakerMuted) "Spk Live" else "Spk Off"
        val contentText = "$transportLabel \u2022 $micLabel \u2022 $spkLabel \u2022 RTT ${"%.1f".format(t.rttMs)} ms"

        return NotificationCompat.Builder(this, CHANNEL_ID)
            .setSmallIcon(R.drawable.ic_voxrelay)
            .setContentTitle(statusTitle)
            .setContentText(contentText)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setContentIntent(openIntent)
            .addAction(
                0,
                if (s.micMuted) "Unmute Mic" else "Mute Mic",
                muteIntent
            )
            .addAction(
                0,
                "Disconnect",
                disconnectIntent
            )
            .build()
    }

    private fun createNotificationChannel() {
        val channel = NotificationChannel(
            CHANNEL_ID,
            "VoxRelay Audio Session",
            NotificationManager.IMPORTANCE_LOW
        ).apply {
            description = "Persistent status and controls for full-duplex audio streaming"
            setShowBadge(false)
        }
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        nm.createNotificationChannel(channel)
    }

    private fun acquireWakeLock() {
        if (wakeLock == null) {
            val pm = getSystemService(Context.POWER_SERVICE) as PowerManager
            wakeLock = pm.newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "VoxRelay::AudioSession").apply {
                setReferenceCounted(false)
            }
        }
        if (wakeLock?.isHeld == false) {
            wakeLock?.acquire(4 * 60 * 60 * 1000L) // 4h safety timeout
        }
    }

    private fun releaseWakeLock() {
        try {
            if (wakeLock?.isHeld == true) {
                wakeLock?.release()
            }
        } catch (_: Exception) {
        }
    }

    private fun acquireWifiLock() {
        try {
            if (wifiLock == null) {
                val wm = applicationContext.getSystemService(Context.WIFI_SERVICE) as? WifiManager
                    ?: return
                val mode = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
                    WifiManager.WIFI_MODE_FULL_LOW_LATENCY
                } else {
                    @Suppress("DEPRECATION")
                    WifiManager.WIFI_MODE_FULL_HIGH_PERF
                }
                wifiLock = wm.createWifiLock(mode, "VoxRelay::UdpStream").apply {
                    setReferenceCounted(false)
                }
            }
            if (wifiLock?.isHeld == false) {
                wifiLock?.acquire()
            }
        } catch (e: Exception) {
            Log.w(TAG, "Failed to acquire WifiLock: ${e.message}")
        }
    }

    private fun releaseWifiLock() {
        try {
            if (wifiLock?.isHeld == true) {
                wifiLock?.release()
            }
        } catch (_: Exception) {
        }
    }

    private fun hasRecordAudioPermission(): Boolean {
        return ContextCompat.checkSelfPermission(
            this,
            Manifest.permission.RECORD_AUDIO
        ) == PackageManager.PERMISSION_GRANTED
    }

    private fun nowEpochUs(): Long = System.currentTimeMillis() * 1000L
    private fun nowMonotonicUs(): Long = System.nanoTime() / 1000L

    companion object {
        private const val TAG = "VoxRelayService"
        private const val CHANNEL_ID = "voxrelay_session"
        private const val NOTIFICATION_ID = 19554

        private const val UPLINK_QUEUE_CAPACITY = 12
        private const val PONG_TIMEOUT_MS = 4000L
        private const val UDP_PUNCH_PROBE_COUNT = 3
        private const val UDP_PUNCH_PROBE_INTERVAL_MS = 100L
        private const val UDP_KEEPALIVE_INTERVAL_MS = 3000L

        const val ACTION_CONNECT = "tech.acam.voxrelay.action.CONNECT"
        const val ACTION_DISCONNECT = "tech.acam.voxrelay.action.DISCONNECT"
        const val ACTION_TOGGLE_MIC_MUTE = "tech.acam.voxrelay.action.TOGGLE_MIC_MUTE"

        const val EXTRA_MODE = "extra_mode"
        const val EXTRA_HOST = "extra_host"
        const val EXTRA_PORT = "extra_port"

        private val _uiState = MutableStateFlow(RelayUiState())
        val uiState: StateFlow<RelayUiState> = _uiState.asStateFlow()

        private val _telemetryState = MutableStateFlow(TelemetryState())
        val telemetryState: StateFlow<TelemetryState> = _telemetryState.asStateFlow()

        @Volatile
        private var instance: VoxRelayService? = null

        fun connect(context: Context, mode: ConnectionMode, host: String, port: Int) {
            val intent = Intent(context, VoxRelayService::class.java).apply {
                action = ACTION_CONNECT
                putExtra(EXTRA_MODE, mode.name)
                putExtra(EXTRA_HOST, host)
                putExtra(EXTRA_PORT, port)
            }
            ContextCompat.startForegroundService(context, intent)
        }

        fun disconnect(context: Context) {
            val inst = instance
            if (inst != null) {
                inst.stopSession(stopService = true)
            } else {
                val intent = Intent(context, VoxRelayService::class.java).apply {
                    action = ACTION_DISCONNECT
                }
                context.startService(intent)
            }
        }

        fun setMode(mode: ConnectionMode) {
            _uiState.update { it.copy(mode = mode) }
        }

        fun setWifiHost(host: String) {
            _uiState.update { it.copy(wifiHost = host) }
        }

        fun setHost(host: String) {
            setWifiHost(host)
        }

        fun setPort(port: Int) {
            _uiState.update { it.copy(tcpPort = port) }
        }

        fun setError(message: String?) {
            _uiState.update { it.copy(lastError = message) }
        }

        fun setMicEnabled(enabled: Boolean) {
            val inst = instance
            if (inst != null) inst.updateMicEnabled(enabled)
            else _uiState.update { it.copy(micEnabled = enabled) }
        }

        fun setSpeakerEnabled(enabled: Boolean) {
            val inst = instance
            if (inst != null) inst.updateSpeakerEnabled(enabled)
            else _uiState.update { it.copy(speakerEnabled = enabled) }
        }

        fun setMicMuted(muted: Boolean) {
            val inst = instance
            if (inst != null) inst.updateMicMuted(muted)
            else _uiState.update { it.copy(micMuted = muted) }
        }

        fun setSpeakerMuted(muted: Boolean) {
            val inst = instance
            if (inst != null) inst.updateSpeakerMuted(muted)
            else _uiState.update { it.copy(speakerMuted = muted) }
        }

        fun setMicGainDb(gainDb: Float, sendControl: Boolean = true) {
            val inst = instance
            if (inst != null) inst.updateMicGainDb(gainDb, sendControl)
            else _uiState.update { it.copy(micGainDb = gainDb.coerceIn(-12f, 18f)) }
        }

        fun setSpeakerVolume(volume: Float, sendControl: Boolean = true) {
            val inst = instance
            if (inst != null) inst.updateSpeakerVolume(volume, sendControl)
            else _uiState.update { it.copy(speakerVolume = volume.coerceIn(0f, 1.5f)) }
        }

        fun syncControlState() {
            val inst = instance ?: return
            if (inst.wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
                inst.sendControlStateAsync()
            }
        }

        fun onAudioPermissionGranted() {
            instance?.notifyAudioPermissionGranted()
        }
    }
}

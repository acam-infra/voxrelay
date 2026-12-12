package tech.acam.voxrelay.service

import android.Manifest
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.bluetooth.BluetoothSocket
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
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.isActive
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
import tech.acam.voxrelay.transport.BluetoothHelper
import tech.acam.voxrelay.ui.MainActivity
import java.io.IOException
import java.net.DatagramSocket
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.Socket
import java.util.concurrent.ArrayBlockingQueue
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicLong
import kotlin.coroutines.coroutineContext

enum class ConnectionMode {
    WIFI_UDP,
    WIFI_DIRECT,
    BLUETOOTH,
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
    val wifiDirectHost: String = "192.168.49.1",
    val bluetoothDeviceAddress: String = "",
    val bluetoothDeviceName: String = "",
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
        get() = when (mode) {
            ConnectionMode.USB_TCP -> "127.0.0.1"
            ConnectionMode.WIFI_DIRECT -> wifiDirectHost
            ConnectionMode.BLUETOOTH -> bluetoothDeviceName.ifBlank { bluetoothDeviceAddress }
            ConnectionMode.WIFI_UDP -> wifiHost
        }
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

    /**
     * Per-generation session ownership container. Encapsulates every socket, stream mux,
     * FEC encoder, uplink queue, and worker coroutine belonging to a single session generation
     * so stale cleanup/error handlers can NEVER close a newer session's sockets or release its locks.
     */
    private class SessionContext(
        val generation: Long,
        val mode: ConnectionMode,
        val host: String,
        val tcpPort: Int
    ) {
        @Volatile var socket: Socket? = null
        @Volatile var bluetoothSocket: BluetoothSocket? = null
        @Volatile var udpSocket: UdpAudioSocket? = null
        @Volatile var mux: TcpStreamMux? = null
        @Volatile var serverAddr: InetAddress? = null
        @Volatile var serverUdpPort: Int = WireConstants.DEFAULT_UDP_PORT
        @Volatile var transport: String = WireConstants.TRANSPORT_UDP
        @Volatile var sessionId: Long = 0L

        val datagramSocket: DatagramSocket?
            get() = udpSocket?.socket

        val fecEncoder = FecEncoder()
        val uplinkQueue = ArrayBlockingQueue<ByteArray>(UPLINK_QUEUE_CAPACITY)
        val uplinkSeq = AtomicLong(0L)
        val lastPongElapsedMs = AtomicLong(0L)

        @Volatile var connectionJob: Job? = null
        @Volatile var pingJob: Job? = null
        @Volatile var uplinkSenderJob: Job? = null
        @Volatile var udpRxJob: Job? = null
        @Volatile var udpKeepaliveJob: Job? = null

        fun closeStreamTransport() {
            try {
                socket?.close()
            } catch (_: Exception) {
            }
            try {
                bluetoothSocket?.close()
            } catch (_: Exception) {
            }
        }

        fun closeTransport() {
            closeStreamTransport()
            try {
                udpSocket?.close()
            } catch (_: Exception) {
            }
            mux = null
            socket = null
            bluetoothSocket = null
            udpSocket = null
        }

        fun cancelWorkers() {
            pingJob?.cancel()
            pingJob = null
            uplinkSenderJob?.cancel()
            uplinkSenderJob = null
            udpRxJob?.cancel()
            udpRxJob = null
            udpKeepaliveJob?.cancel()
            udpKeepaliveJob = null
        }
    }

    private val serviceScope = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    // Single-threaded dispatcher serializing all stopSession / reconfigureAudioPaths calls off Main Thread.
    private val audioControlExecutor = Executors.newSingleThreadExecutor { r ->
        Thread(r, "VoxRelay-AudioControl").apply { isDaemon = true }
    }
    private val audioControlDispatcher = audioControlExecutor.asCoroutineDispatcher()

    private lateinit var audioEngine: FullDuplexAudioEngine
    private val jitterBuffer = JitterBuffer()

    private val controlSeq = AtomicLong(1L)
    private val wantConnected = AtomicBoolean(false)
    private val sessionGeneration = AtomicLong(0L)

    @Volatile private var activeSession: SessionContext? = null
    private var uiMeterJob: Job? = null

    private val powerLockGuard = Any()
    private var wakeLock: PowerManager.WakeLock? = null
    private var wifiLock: WifiManager.WifiLock? = null

    override fun onCreate() {
        super.onCreate()
        instance = this
        createNotificationChannel()
        audioEngine = FullDuplexAudioEngine(this)
        audioEngine.setOnAudioErrorListener {
            val session = activeSession
            if (session != null && wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
                Log.w(TAG, "Audio engine reported dead object; scheduling full recovery")
                scheduleReconfigureAudioPaths(session, forceRestart = true)
            }
        }
        audioEngine.registerDeviceMonitor { headset ->
            _uiState.update { it.copy(headsetConnected = headset) }
            val session = activeSession
            if (session != null && wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
                scheduleReconfigureAudioPaths(session, forceRestart = true)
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
                val host = intent.getStringExtra(EXTRA_HOST) ?: when (mode) {
                    ConnectionMode.USB_TCP -> "127.0.0.1"
                    ConnectionMode.WIFI_DIRECT -> _uiState.value.wifiDirectHost
                    ConnectionMode.BLUETOOTH -> _uiState.value.bluetoothDeviceAddress
                    ConnectionMode.WIFI_UDP -> _uiState.value.wifiHost
                }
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
        sessionGeneration.incrementAndGet()
        wantConnected.set(false)
        val prev = activeSession
        activeSession = null
        prev?.cancelWorkers()
        prev?.closeTransport()
        prev?.connectionJob?.cancel()
        if (prev != null) {
            drainAndRecycleUplinkQueue(prev)
        }
        uiMeterJob?.cancel()
        uiMeterJob = null
        audioEngine.release()
        jitterBuffer.reset()
        releaseWifiLock()
        releaseWakeLock()
        serviceScope.cancel()
        audioControlExecutor.shutdownNow()
        if (instance === this) {
            instance = null
        }
        super.onDestroy()
    }

    private fun isCurrentSession(session: SessionContext): Boolean {
        return activeSession === session && sessionGeneration.get() == session.generation
    }

    private fun isUdpTransport(transport: String): Boolean {
        return transport == WireConstants.TRANSPORT_UDP ||
            transport == WireConstants.TRANSPORT_WIFI_DIRECT
    }

    private fun isStreamTransport(transport: String): Boolean {
        return transport == WireConstants.TRANSPORT_TCP ||
            transport == WireConstants.TRANSPORT_BLUETOOTH
    }

    fun startSession(mode: ConnectionMode, host: String, tcpPort: Int) {
        val trimmedHost = host.trim()
        val targetHost = when (mode) {
            ConnectionMode.USB_TCP -> "127.0.0.1"
            ConnectionMode.WIFI_DIRECT -> trimmedHost.ifBlank { _uiState.value.wifiDirectHost }
            ConnectionMode.BLUETOOTH -> trimmedHost.ifBlank { _uiState.value.bluetoothDeviceAddress }
            ConnectionMode.WIFI_UDP -> trimmedHost.ifBlank { _uiState.value.wifiHost }
        }
        val targetPort = tcpPort.coerceIn(1, 65535)

        val gen = sessionGeneration.incrementAndGet()
        val previous = activeSession
        val session = SessionContext(
            generation = gen,
            mode = mode,
            host = targetHost,
            tcpPort = targetPort
        )
        activeSession = session
        wantConnected.set(true)

        _uiState.update {
            it.copy(
                mode = mode,
                wifiHost = if (mode == ConnectionMode.WIFI_UDP && trimmedHost.isNotBlank()) trimmedHost else it.wifiHost,
                wifiDirectHost = if (mode == ConnectionMode.WIFI_DIRECT && trimmedHost.isNotBlank()) trimmedHost else it.wifiDirectHost,
                bluetoothDeviceAddress = if (mode == ConnectionMode.BLUETOOTH && trimmedHost.isNotBlank()) trimmedHost else it.bluetoothDeviceAddress,
                tcpPort = targetPort,
                status = ConnectionStatus.CONNECTING,
                lastError = null
            )
        }

        startForegroundSafely()

        session.connectionJob = serviceScope.launch {
            // Strictly close the previous generation's sockets and join() its connectionJob
            // before starting the new generation so old handlers can never interfere.
            if (previous != null) {
                previous.cancelWorkers()
                previous.closeTransport()
                previous.connectionJob?.cancel()
                try {
                    previous.connectionJob?.join()
                } catch (_: Exception) {
                }
                drainAndRecycleUplinkQueue(previous)
            }

            if (!isCurrentSession(session) || !wantConnected.get()) return@launch
            runConnectionLoop(session)
        }

        startMeterTicker()
    }

    /**
     * Serializes session teardown off the Main Thread to avoid ANRs and races with
     * [reconfigureAudioPathsSerialized] and [runConnectionLoop].
     */
    fun stopSession(stopService: Boolean) {
        val stopGen = sessionGeneration.incrementAndGet()
        wantConnected.set(false)
        val previous = activeSession
        activeSession = null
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
            if (previous != null) {
                previous.cancelWorkers()
                previous.closeTransport()
                previous.connectionJob?.cancel()
                try {
                    previous.connectionJob?.join()
                } catch (_: Exception) {
                }
                drainAndRecycleUplinkQueue(previous)
            }

            if (sessionGeneration.get() == stopGen && !wantConnected.get()) {
                audioEngine.stopAll()
                jitterBuffer.reset()
                releaseWifiLock()
                releaseWakeLock()

                if (stopService) {
                    try {
                        ServiceCompat.stopForeground(this@VoxRelayService, ServiceCompat.STOP_FOREGROUND_REMOVE)
                    } catch (_: Exception) {
                    }
                    stopSelf()
                }
            }
        }
    }

    fun updateMicEnabled(enabled: Boolean) {
        localMicEnabled = enabled
        _uiState.update { it.copy(micEnabled = enabled) }
        val session = activeSession
        if (session != null && wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
            scheduleReconfigureAudioPaths(session, forceRestart = false)
            sendControlStateAsync(session)
        }
        updateNotification()
    }

    fun updateSpeakerEnabled(enabled: Boolean) {
        _uiState.update { it.copy(speakerEnabled = enabled) }
        val session = activeSession
        if (session != null && wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
            scheduleReconfigureAudioPaths(session, forceRestart = false)
            sendControlStateAsync(session)
        }
        updateNotification()
    }

    fun updateMicMuted(muted: Boolean) {
        localMicMuted = muted
        audioEngine.micMuted = muted
        _uiState.update { it.copy(micMuted = muted) }
        val session = activeSession
        if (session != null && wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
            sendControlStateAsync(session)
        }
        updateNotification()
    }

    fun updateSpeakerMuted(muted: Boolean) {
        audioEngine.speakerMuted = muted
        _uiState.update { it.copy(speakerMuted = muted) }
        val session = activeSession
        if (session != null && wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
            sendControlStateAsync(session)
        }
    }

    fun updateMicGainDb(gainDb: Float, sendControl: Boolean = true) {
        val clamped = gainDb.coerceIn(-12f, 18f)
        audioEngine.micGainDb = clamped
        _uiState.update { it.copy(micGainDb = clamped) }
        val session = activeSession
        if (sendControl && session != null && wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
            sendControlStateAsync(session)
        }
    }

    fun updateSpeakerVolume(volume: Float, sendControl: Boolean = true) {
        val clamped = volume.coerceIn(0f, 1.5f)
        audioEngine.speakerVolume = clamped
        _uiState.update { it.copy(speakerVolume = clamped) }
        val session = activeSession
        if (sendControl && session != null && wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
            sendControlStateAsync(session)
        }
    }

    fun notifyAudioPermissionGranted() {
        val session = activeSession
        if (session != null && wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED && _uiState.value.micEnabled) {
            scheduleReconfigureAudioPaths(session, forceRestart = false)
        }
    }

    private suspend fun runConnectionLoop(session: SessionContext) {
        var backoffMs = 1000L
        while (wantConnected.get() && isCurrentSession(session) && coroutineContext.isActive) {
            try {
                runSingleConnection(session)
                backoffMs = 1000L
            } catch (e: Exception) {
                if (!wantConnected.get() || !isCurrentSession(session)) break
                Log.w(TAG, "Connection dropped (gen=${session.generation}): ${e.message}")
                _uiState.update {
                    it.copy(
                        status = ConnectionStatus.RECONNECTING,
                        lastError = e.message ?: "Connection lost"
                    )
                }
                updateNotification()
            } finally {
                session.cancelWorkers()
                session.closeTransport()
                drainAndRecycleUplinkQueue(session)
                withContext(NonCancellable + audioControlDispatcher) {
                    if (isCurrentSession(session)) {
                        audioEngine.stopAll()
                        releaseWifiLock()
                        releaseWakeLock()
                    }
                }
            }

            if (!wantConnected.get() || !isCurrentSession(session)) break
            _uiState.update { it.copy(status = ConnectionStatus.RECONNECTING) }
            updateNotification()
            delay(backoffMs)
            backoffMs = (backoffMs * 2L).coerceAtMost(5000L)
        }
    }

    private suspend fun runSingleConnection(session: SessionContext) {
        if (!isCurrentSession(session)) return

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

        val mux: TcpStreamMux
        val requestedTransport: String
        val udpSocket: UdpAudioSocket?
        val requestedSpeakerChannels: Int

        if (session.mode == ConnectionMode.BLUETOOTH) {
            val btSocket = BluetoothHelper.connectRfcomm(this, session.host)
            session.bluetoothSocket = btSocket

            if (!isCurrentSession(session) || !wantConnected.get()) {
                session.closeTransport()
                return
            }

            mux = TcpStreamMux(btSocket.inputStream, btSocket.outputStream)
            session.mux = mux
            requestedTransport = WireConstants.TRANSPORT_BLUETOOTH
            udpSocket = null
            // Mono speaker + mono mic fits Bluetooth Classic EDR bandwidth cleanly without stutter.
            requestedSpeakerChannels = 1
        } else {
            val socket = Socket()
            socket.tcpNoDelay = true
            socket.keepAlive = true
            session.socket = socket
            socket.connect(InetSocketAddress(session.host, session.tcpPort), 5000)

            if (!isCurrentSession(session) || !wantConnected.get()) {
                session.closeTransport()
                return
            }

            mux = TcpStreamMux(socket.getInputStream(), socket.getOutputStream())
            session.mux = mux

            requestedTransport = when (session.mode) {
                ConnectionMode.USB_TCP -> WireConstants.TRANSPORT_TCP
                ConnectionMode.WIFI_DIRECT -> WireConstants.TRANSPORT_WIFI_DIRECT
                else -> WireConstants.TRANSPORT_UDP
            }

            udpSocket = if (isUdpTransport(requestedTransport)) {
                openUdpSocketPreferred()
            } else {
                null
            }
            requestedSpeakerChannels = WireConstants.DEFAULT_SPEAKER_CHANNELS
        }

        session.udpSocket = udpSocket

        val state = _uiState.value
        val hello = HelloPayload(
            deviceName = "${Build.MANUFACTURER} ${Build.MODEL}".trim(),
            clientVersion = WireConstants.CLIENT_VERSION,
            micEnabled = state.micEnabled,
            speakerEnabled = state.speakerEnabled,
            sampleRate = WireConstants.DEFAULT_SAMPLE_RATE,
            micChannels = WireConstants.DEFAULT_MIC_CHANNELS,
            speakerChannels = requestedSpeakerChannels,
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

        if (!isCurrentSession(session) || !wantConnected.get()) {
            session.closeTransport()
            return
        }

        session.sessionId = ack.sessionId
        session.transport = ack.transport
        session.serverAddr = if (session.mode == ConnectionMode.BLUETOOTH) {
            null
        } else {
            InetAddress.getByName(session.host)
        }
        session.serverUdpPort = ack.udpPort

        jitterBuffer.reset()
        drainAndRecycleUplinkQueue(session)
        session.fecEncoder.reset()
        session.uplinkSeq.set(0L)
        session.lastPongElapsedMs.set(SystemClock.elapsedRealtime())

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

        // Configure audio paths & scoped power locks serialized on audioControlDispatcher.
        withContext(audioControlDispatcher) {
            reconfigureAudioPathsSerialized(session, forceRestart = true)
        }

        session.pingJob = serviceScope.launch {
            runPingAndStatsLoop(session, mux)
        }
        session.uplinkSenderJob = serviceScope.launch {
            runUplinkSenderLoop(session, mux, udpSocket)
        }
        session.udpRxJob = if (isUdpTransport(session.transport) && udpSocket != null) {
            serviceScope.launch {
                runUdpReceiveLoop(session, udpSocket)
            }
        } else {
            null
        }
        session.udpKeepaliveJob = if (isUdpTransport(session.transport) && udpSocket != null) {
            serviceScope.launch {
                runUdpPunchAndKeepaliveLoop(session, udpSocket)
            }
        } else {
            null
        }

        try {
            while (wantConnected.get() && isCurrentSession(session) && coroutineContext.isActive) {
                val frame = mux.readFrame() ?: throw IOException("Server closed stream")
                if (!isCurrentSession(session)) break
                when (frame) {
                    is TcpFrame.Control -> handleControlFrame(session, frame.frame)
                    is TcpFrame.Audio -> handleDownlinkPacket(session, frame.packet)
                }
            }
        } finally {
            session.cancelWorkers()
            if (isCurrentSession(session)) {
                releaseWifiLock()
                releaseWakeLock()
            }
        }
    }

    private fun openUdpSocketPreferred(): UdpAudioSocket {
        return try {
            UdpAudioSocket(localPort = WireConstants.DEFAULT_UDP_PORT, soTimeoutMs = 250)
        } catch (_: Exception) {
            UdpAudioSocket(localPort = 0, soTimeoutMs = 250)
        }
    }

    private fun sendUdpRegistrationProbe(session: SessionContext, udpSocket: UdpAudioSocket) {
        val addr = session.serverAddr ?: return
        val probe = AudioPacket(
            flags = 0,
            channels = WireConstants.DEFAULT_MIC_CHANNELS,
            sessionId = session.sessionId,
            seq = 0L,
            timestampUs = nowEpochUs(),
            payload = ByteArray(0)
        )
        runCatching {
            udpSocket.send(probe, addr, session.serverUdpPort)
        }
    }

    /**
     * Sends 3 spaced UDP punch probes on connect for reliable NAT/endpoint registration,
     * followed by a 3 s zero-byte UDP keepalive whenever mic uplink is disabled.
     */
    private suspend fun runUdpPunchAndKeepaliveLoop(session: SessionContext, udpSocket: UdpAudioSocket) {
        repeat(UDP_PUNCH_PROBE_COUNT) { idx ->
            if (!wantConnected.get() || !isCurrentSession(session) || udpSocket.socket.isClosed) return
            sendUdpRegistrationProbe(session, udpSocket)
            if (idx < UDP_PUNCH_PROBE_COUNT - 1) {
                delay(UDP_PUNCH_PROBE_INTERVAL_MS)
            }
        }

        while (wantConnected.get() && isCurrentSession(session) && coroutineContext.isActive && !udpSocket.socket.isClosed) {
            delay(UDP_KEEPALIVE_INTERVAL_MS)
            if (!_uiState.value.micEnabled && isUdpTransport(session.transport)) {
                sendUdpRegistrationProbe(session, udpSocket)
            }
        }
    }

    /**
     * Dedicated uplink sender coroutine that exclusively owns [SessionContext.fecEncoder],
     * drains [SessionContext.uplinkQueue] off the real-time AudioCapture thread, and recycles
     * each PCM buffer back to [FullDuplexAudioEngine.recycleUplinkBuffer] AFTER network send
     * and FEC encoding complete.
     */
    private suspend fun runUplinkSenderLoop(
        session: SessionContext,
        mux: TcpStreamMux,
        udpSocket: UdpAudioSocket?
    ) {
        var consecutiveUdpErrors = 0

        while (wantConnected.get() && isCurrentSession(session) && coroutineContext.isActive) {
            val pcm16Le = try {
                session.uplinkQueue.poll(100L, TimeUnit.MILLISECONDS)
            } catch (_: InterruptedException) {
                break
            } ?: continue

            var udpBackoffMs = 0L
            var shouldBreak = false
            try {
                val seq = session.uplinkSeq.getAndIncrement() and 0xFFFFFFFFL
                val tsUs = nowEpochUs()
                val packet = AudioPacket(
                    flags = 0, // Uplink, non-FEC, PCM16LE
                    channels = WireConstants.DEFAULT_MIC_CHANNELS,
                    sessionId = session.sessionId,
                    seq = seq,
                    timestampUs = tsUs,
                    payload = pcm16Le
                )

                if (isStreamTransport(session.transport)) {
                    // Reliable stream mode (USB TCP or Bluetooth RFCOMM): FEC disabled.
                    try {
                        mux.writeAudio(packet)
                    } catch (e: Exception) {
                        Log.w(TAG, "Stream uplink audio write failed (gen=${session.generation}): ${e.message}")
                        session.closeStreamTransport()
                        shouldBreak = true
                    }
                } else {
                    val udp = udpSocket
                    val addr = session.serverAddr
                    if (udp != null && addr != null) {
                        try {
                            udp.send(packet, addr, session.serverUdpPort)
                            val fecBlock = session.fecEncoder.addPacket(seq, pcm16Le)
                            if (fecBlock != null) {
                                val fecPacket = AudioPacket(
                                    flags = WireConstants.FLAG_IS_FEC,
                                    channels = WireConstants.DEFAULT_MIC_CHANNELS,
                                    sessionId = session.sessionId,
                                    seq = fecBlock.baseSeq,
                                    timestampUs = tsUs,
                                    payload = fecBlock.fecPayload
                                )
                                udp.send(fecPacket, addr, session.serverUdpPort)
                            }
                            consecutiveUdpErrors = 0
                        } catch (e: Exception) {
                            if (!wantConnected.get() || !isCurrentSession(session) || udp.socket.isClosed) {
                                shouldBreak = true
                            } else {
                                consecutiveUdpErrors++
                                udpBackoffMs = (consecutiveUdpErrors * 50L).coerceAtMost(500L)
                                if (consecutiveUdpErrors == 1 || consecutiveUdpErrors % 10 == 0) {
                                    Log.w(TAG, "UDP uplink send error (#$consecutiveUdpErrors): ${e.message}")
                                }
                            }
                        }
                    }
                }
            } finally {
                // Return buffer to pool strictly AFTER network send + FEC encoding finish.
                audioEngine.recycleUplinkBuffer(pcm16Le)
            }

            if (shouldBreak) break
            if (udpBackoffMs > 0L) {
                delay(udpBackoffMs)
            }
        }
    }

    private suspend fun runPingAndStatsLoop(session: SessionContext, mux: TcpStreamMux) {
        var tick = 0
        while (wantConnected.get() && isCurrentSession(session) && coroutineContext.isActive) {
            delay(500L)

            val sinceLastPongMs = SystemClock.elapsedRealtime() - session.lastPongElapsedMs.get()
            if (sinceLastPongMs > PONG_TIMEOUT_MS) {
                Log.w(TAG, "Pong timeout (${sinceLastPongMs}ms > ${PONG_TIMEOUT_MS}ms, gen=${session.generation}); closing transport")
                session.closeStreamTransport()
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
                Log.w(TAG, "Ping/stats send failed (gen=${session.generation}): ${e.message}")
                session.closeStreamTransport()
                break
            }
        }
    }

    private suspend fun runUdpReceiveLoop(session: SessionContext, udpSocket: UdpAudioSocket) {
        val buf = ByteArray(WireConstants.AUDIO_HEADER_SIZE + WireConstants.MAX_AUDIO_PAYLOAD_LEN)
        var consecutiveErrors = 0
        while (wantConnected.get() && isCurrentSession(session) && coroutineContext.isActive && !udpSocket.socket.isClosed) {
            try {
                val packet = udpSocket.receive(buf)
                consecutiveErrors = 0
                if (packet != null) {
                    handleDownlinkPacket(session, packet)
                }
            } catch (e: Exception) {
                if (!wantConnected.get() || !isCurrentSession(session) || udpSocket.socket.isClosed) break
                consecutiveErrors++
                val backoffMs = (consecutiveErrors * 50L).coerceAtMost(500L)
                if (consecutiveErrors == 1 || consecutiveErrors % 10 == 0) {
                    Log.w(TAG, "UDP receive error (#$consecutiveErrors): ${e.message}")
                }
                delay(backoffMs)
            }
        }
    }

    private fun handleControlFrame(session: SessionContext, frame: ControlFrame) {
        if (!isCurrentSession(session)) return
        when (frame.type) {
            WireConstants.TYPE_PONG -> {
                session.lastPongElapsedMs.set(SystemClock.elapsedRealtime())
                val pong = PingPongPayload.fromJson(frame.payload)
                if (pong.clientTsUs > 0L) {
                    val rttMs = ((nowMonotonicUs() - pong.clientTsUs).coerceAtLeast(0L)) / 1000.0
                    _telemetryState.update { it.copy(rttMs = rttMs) }
                }
            }

            WireConstants.TYPE_PING -> {
                val ping = PingPongPayload.fromJson(frame.payload)
                val pong = PingPongPayload(clientTsUs = ping.clientTsUs, serverTsUs = nowEpochUs())
                val mux = session.mux ?: return
                serviceScope.launch {
                    if (!isCurrentSession(session)) return@launch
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
                        Log.w(TAG, "Pong reply failed (gen=${session.generation}): ${e.message}")
                        session.closeStreamTransport()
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

                // Local Mic Mute Privacy Gate:
                // Remote Desktop control may mute/disable the mic or adjust gain/volume,
                // but MUST NEVER silently unmute a locally muted phone mic or re-enable
                // a locally disabled mic.
                val effectiveMicEnabled = if (!localMicEnabled) false else ctrl.micEnabled
                val effectiveMicMuted = if (localMicMuted) true else ctrl.micMuted
                if (effectiveMicEnabled != ctrl.micEnabled || effectiveMicMuted != ctrl.micMuted) {
                    Log.i(
                        TAG,
                        "Privacy gate blocked remote mic override " +
                            "(remote enabled=${ctrl.micEnabled}, muted=${ctrl.micMuted}; " +
                            "local enabled=$localMicEnabled, muted=$localMicMuted)"
                    )
                }

                audioEngine.micMuted = effectiveMicMuted
                audioEngine.speakerMuted = ctrl.speakerMuted
                audioEngine.micGainDb = ctrl.micGainDb.toFloat().coerceIn(-12f, 18f)
                audioEngine.speakerVolume = ctrl.speakerVolume.toFloat().coerceIn(0f, 1.5f)
                val prev = _uiState.value
                val pathsChanged = prev.micEnabled != effectiveMicEnabled || prev.speakerEnabled != ctrl.speakerEnabled
                _uiState.update {
                    it.copy(
                        micEnabled = effectiveMicEnabled,
                        speakerEnabled = ctrl.speakerEnabled,
                        micMuted = effectiveMicMuted,
                        speakerMuted = ctrl.speakerMuted,
                        micGainDb = audioEngine.micGainDb,
                        speakerVolume = audioEngine.speakerVolume
                    )
                }
                if (pathsChanged) {
                    scheduleReconfigureAudioPaths(session, forceRestart = false)
                }
                updateNotification()
            }
        }
    }

    private fun handleDownlinkPacket(session: SessionContext, packet: AudioPacket) {
        if (!isCurrentSession(session)) return
        if (!packet.isDownlink) return
        if (packet.isOpus) return
        if (packet.channels !in 1..2) return
        if (!packet.isFec && packet.payload.isEmpty()) return
        if (session.sessionId != 0L && packet.sessionId != 0L && packet.sessionId != session.sessionId) {
            return
        }
        if (!_uiState.value.speakerEnabled) return

        // Downlink AudioTrack runs at 48 kHz stereo; upmix mono Bluetooth downlink frames cleanly.
        val normalized = if (!packet.isFec && packet.channels == 1) {
            packet.copy(channels = 2, payload = monoToStereoPcm16Le(packet.payload))
        } else {
            packet
        }
        jitterBuffer.pushPacket(normalized)
    }

    private fun monoToStereoPcm16Le(mono: ByteArray): ByteArray {
        val sampleCount = mono.size / 2
        val stereo = ByteArray(sampleCount * 4)
        for (i in 0 until sampleCount) {
            val lo = mono[i * 2]
            val hi = mono[i * 2 + 1]
            val dst = i * 4
            stereo[dst] = lo
            stereo[dst + 1] = hi
            stereo[dst + 2] = lo
            stereo[dst + 3] = hi
        }
        return stereo
    }

    private fun scheduleReconfigureAudioPaths(session: SessionContext, forceRestart: Boolean = false) {
        serviceScope.launch(audioControlDispatcher) {
            reconfigureAudioPathsSerialized(session, forceRestart)
        }
    }

    /**
     * Must ONLY be called on [audioControlDispatcher].
     * Implements independent per-direction hardware control: disabling Mic stops ONLY capture
     * (leaving playback uninterrupted), and disabling Speaker stops ONLY playback (leaving
     * capture uninterrupted). Full teardown happens only when [forceRestart] is true (initial
     * connect, headset change, or ERROR_DEAD_OBJECT recovery).
     */
    private fun reconfigureAudioPathsSerialized(
        session: SessionContext,
        forceRestart: Boolean = false
    ) {
        if (!isCurrentSession(session) || !wantConnected.get() || _uiState.value.status != ConnectionStatus.CONNECTED) {
            return
        }
        val state = _uiState.value
        audioEngine.micMuted = state.micMuted
        audioEngine.speakerMuted = state.speakerMuted
        audioEngine.micGainDb = state.micGainDb
        audioEngine.speakerVolume = state.speakerVolume

        val canCapture = state.micEnabled && hasRecordAudioPermission()
        val canPlayback = state.speakerEnabled

        if (forceRestart) {
            audioEngine.stopAll()
            drainAndRecycleUplinkQueue(session)
        } else {
            if (!canCapture && audioEngine.isCaptureRunning) {
                audioEngine.stopCapture()
                drainAndRecycleUplinkQueue(session)
            }
            if (!canPlayback && audioEngine.isPlaybackRunning) {
                audioEngine.stopPlayback()
                jitterBuffer.reset()
            }
        }

        if (canCapture || canPlayback) {
            audioEngine.prepareAudioSession(micActive = canCapture, speakerActive = canPlayback)
        } else {
            audioEngine.releaseAudioSession()
        }

        if (canPlayback && !audioEngine.isPlaybackRunning) {
            jitterBuffer.reset()
            audioEngine.startPlayback(micActive = canCapture) {
                jitterBuffer.popFrame()
            }
        }

        if (canCapture) {
            audioEngine.startCapture(speakerActive = canPlayback) { pcmBytes, _ ->
                // Non-blocking drop-oldest enqueue; real-time capture thread never blocks on I/O.
                // Recycle any dropped buffer back to the free-buffer pool immediately.
                while (!session.uplinkQueue.offer(pcmBytes)) {
                    val dropped = session.uplinkQueue.poll()
                    if (dropped != null) {
                        audioEngine.recycleUplinkBuffer(dropped)
                    }
                }
            }
        }

        updatePowerLocks(session)

        _uiState.update {
            it.copy(
                headsetConnected = audioEngine.headsetConnected,
                aecActive = audioEngine.aecActive
            )
        }
    }

    private fun drainAndRecycleUplinkQueue(session: SessionContext) {
        while (true) {
            val buf = session.uplinkQueue.poll() ?: break
            audioEngine.recycleUplinkBuffer(buf)
        }
    }

    private fun sendControlStateAsync(session: SessionContext) {
        val mux = session.mux ?: return
        serviceScope.launch {
            if (!isCurrentSession(session)) return@launch
            try {
                sendControlStateLocked(mux)
            } catch (e: Exception) {
                Log.w(TAG, "Control state send failed (gen=${session.generation}): ${e.message}")
                session.closeStreamTransport()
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

    /**
     * Zero-wakeup telemetry ticker: suspends without timers whenever disconnected OR when
     * `_telemetryState.subscriptionCount.value == 0` (app is in background).
     */
    private fun startMeterTicker() {
        uiMeterJob?.cancel()
        uiMeterJob = serviceScope.launch {
            while (isActive) {
                if (!wantConnected.get() || _uiState.value.status != ConnectionStatus.CONNECTED) {
                    _uiState.first { !wantConnected.get() || it.status == ConnectionStatus.CONNECTED }
                    if (!wantConnected.get()) break
                }
                if (_telemetryState.subscriptionCount.value == 0) {
                    _telemetryState.subscriptionCount.first { it > 0 }
                    if (!wantConnected.get()) break
                    if (_uiState.value.status != ConnectionStatus.CONNECTED) continue
                }

                delay(50L)
                if (_telemetryState.subscriptionCount.value == 0 ||
                    _uiState.value.status != ConnectionStatus.CONNECTED
                ) {
                    continue
                }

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

    /**
     * Scopes WakeLock and WifiLock strictly to active streaming (CONNECTED with at least one
     * audio direction enabled). WifiLock is acquired ONLY for Wi-Fi UDP / Wi-Fi Direct modes
     * and never for Bluetooth or USB TCP.
     */
    private fun updatePowerLocks(session: SessionContext?) {
        val state = _uiState.value
        val activeStreaming = session != null &&
            isCurrentSession(session) &&
            wantConnected.get() &&
            state.status == ConnectionStatus.CONNECTED &&
            ((state.micEnabled && hasRecordAudioPermission()) || state.speakerEnabled)

        if (session != null && activeStreaming) {
            acquireWakeLock()
            val needsWifiLock = isUdpTransport(session.transport) &&
                (session.mode == ConnectionMode.WIFI_UDP || session.mode == ConnectionMode.WIFI_DIRECT)
            if (needsWifiLock) {
                acquireWifiLock()
            } else {
                releaseWifiLock()
            }
        } else {
            releaseWifiLock()
            releaseWakeLock()
        }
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

        val transportLabel = when (s.mode) {
            ConnectionMode.USB_TCP -> "USB TCP"
            ConnectionMode.WIFI_DIRECT -> "Wi-Fi Direct"
            ConnectionMode.BLUETOOTH -> "Bluetooth"
            ConnectionMode.WIFI_UDP -> "Wi-Fi UDP"
        }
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

    private fun acquireWakeLock() = synchronized(powerLockGuard) {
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

    private fun releaseWakeLock() = synchronized(powerLockGuard) {
        try {
            if (wakeLock?.isHeld == true) {
                wakeLock?.release()
            }
        } catch (_: Exception) {
        }
    }

    private fun acquireWifiLock() = synchronized(powerLockGuard) {
        try {
            if (wifiLock == null) {
                val wm = applicationContext.getSystemService(Context.WIFI_SERVICE) as? WifiManager
                    ?: return@synchronized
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

    private fun releaseWifiLock() = synchronized(powerLockGuard) {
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

        // Local user privacy intent: remote TYPE_CONTROL snapshots may never unmute or re-enable
        // the phone microphone when the local user has muted or disabled it.
        @Volatile private var localMicEnabled: Boolean = true
        @Volatile private var localMicMuted: Boolean = false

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

        fun setWifiDirectHost(host: String) {
            _uiState.update { it.copy(wifiDirectHost = host) }
        }

        fun setBluetoothDevice(address: String, name: String) {
            _uiState.update {
                it.copy(
                    bluetoothDeviceAddress = address,
                    bluetoothDeviceName = name
                )
            }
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
            localMicEnabled = enabled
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
            localMicMuted = muted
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
            val session = inst.activeSession ?: return
            if (inst.wantConnected.get() && _uiState.value.status == ConnectionStatus.CONNECTED) {
                inst.sendControlStateAsync(session)
            }
        }

        fun onAudioPermissionGranted() {
            instance?.notifyAudioPermissionGranted()
        }
    }
}

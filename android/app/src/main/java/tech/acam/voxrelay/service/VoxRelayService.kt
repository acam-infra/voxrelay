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
import android.os.Build
import android.os.IBinder
import android.os.PowerManager
import android.util.Log
import androidx.core.app.NotificationCompat
import androidx.core.app.ServiceCompat
import androidx.core.content.ContextCompat
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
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

data class RelayUiState(
    val status: ConnectionStatus = ConnectionStatus.DISCONNECTED,
    val mode: ConnectionMode = ConnectionMode.WIFI_UDP,
    val host: String = "192.168.1.100",
    val tcpPort: Int = WireConstants.DEFAULT_TCP_PORT,
    val serverName: String = "",
    val sessionId: Long = 0L,
    val micEnabled: Boolean = true,
    val speakerEnabled: Boolean = true,
    val micMuted: Boolean = false,
    val speakerMuted: Boolean = false,
    val micGainDb: Float = 0f,
    val speakerVolume: Float = 1.0f,
    val uplinkRms: Float = 0f,
    val downlinkRms: Float = 0f,
    val rttMs: Double = 0.0,
    val uplinkLossPct: Double = 0.0,
    val uplinkJitterMs: Double = 0.0,
    val downlinkLossPct: Double = 0.0,
    val downlinkJitterMs: Double = 0.0,
    val jitterTargetMs: Int = 25,
    val headsetConnected: Boolean = false,
    val aecActive: Boolean = false,
    val lastError: String? = null
)

class VoxRelayService : Service() {

    private val serviceScope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private lateinit var audioEngine: FullDuplexAudioEngine
    private val jitterBuffer = JitterBuffer()
    private val fecEncoder = FecEncoder()

    private val controlSeq = AtomicLong(1L)
    private val uplinkSeq = AtomicLong(0L)
    private val wantConnected = AtomicBoolean(false)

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

    override fun onCreate() {
        super.onCreate()
        instance = this
        createNotificationChannel()
        audioEngine = FullDuplexAudioEngine(this)
        audioEngine.registerDeviceMonitor { headset ->
            _uiState.update { it.copy(headsetConnected = headset) }
            if (_uiState.value.status == ConnectionStatus.CONNECTED) {
                reconfigureAudioPaths()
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
                    ?: if (mode == ConnectionMode.USB_TCP) "127.0.0.1" else _uiState.value.host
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
        stopSession(stopService = false)
        audioEngine.release()
        serviceScope.cancel()
        if (instance === this) {
            instance = null
        }
        super.onDestroy()
    }

    fun startSession(mode: ConnectionMode, host: String, tcpPort: Int) {
        val targetHost = if (mode == ConnectionMode.USB_TCP) "127.0.0.1" else host.trim()
        val targetPort = tcpPort.coerceIn(1, 65535)

        _uiState.update {
            it.copy(
                mode = mode,
                host = targetHost,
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

    fun stopSession(stopService: Boolean) {
        wantConnected.set(false)
        connectionJob?.cancel()
        connectionJob = null
        uiMeterJob?.cancel()
        uiMeterJob = null

        closeTransport()
        audioEngine.stopAll()
        jitterBuffer.reset()
        fecEncoder.reset()
        releaseWakeLock()

        _uiState.update {
            it.copy(
                status = ConnectionStatus.DISCONNECTED,
                sessionId = 0L,
                serverName = "",
                uplinkRms = 0f,
                downlinkRms = 0f,
                rttMs = 0.0,
                aecActive = false
            )
        }

        if (stopService) {
            ServiceCompat.stopForeground(this, ServiceCompat.STOP_FOREGROUND_REMOVE)
            stopSelf()
        }
    }

    fun updateMicEnabled(enabled: Boolean) {
        _uiState.update { it.copy(micEnabled = enabled) }
        if (_uiState.value.status == ConnectionStatus.CONNECTED) {
            reconfigureAudioPaths()
            sendControlStateAsync()
        }
        updateNotification()
    }

    fun updateSpeakerEnabled(enabled: Boolean) {
        _uiState.update { it.copy(speakerEnabled = enabled) }
        if (_uiState.value.status == ConnectionStatus.CONNECTED) {
            reconfigureAudioPaths()
            sendControlStateAsync()
        }
        updateNotification()
    }

    fun updateMicMuted(muted: Boolean) {
        audioEngine.micMuted = muted
        _uiState.update { it.copy(micMuted = muted) }
        if (_uiState.value.status == ConnectionStatus.CONNECTED) {
            sendControlStateAsync()
        }
        updateNotification()
    }

    fun updateSpeakerMuted(muted: Boolean) {
        audioEngine.speakerMuted = muted
        _uiState.update { it.copy(speakerMuted = muted) }
        if (_uiState.value.status == ConnectionStatus.CONNECTED) {
            sendControlStateAsync()
        }
    }

    fun updateMicGainDb(gainDb: Float) {
        val clamped = gainDb.coerceIn(-12f, 18f)
        audioEngine.micGainDb = clamped
        _uiState.update { it.copy(micGainDb = clamped) }
        if (_uiState.value.status == ConnectionStatus.CONNECTED) {
            sendControlStateAsync()
        }
    }

    fun updateSpeakerVolume(volume: Float) {
        val clamped = volume.coerceIn(0f, 1.5f)
        audioEngine.speakerVolume = clamped
        _uiState.update { it.copy(speakerVolume = clamped) }
        if (_uiState.value.status == ConnectionStatus.CONNECTED) {
            sendControlStateAsync()
        }
    }

    private suspend fun runConnectionLoop(mode: ConnectionMode, host: String, tcpPort: Int) {
        var backoffMs = 1000L
        while (wantConnected.get() && serviceScope.isActive) {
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
                audioEngine.stopAll()
                closeTransport()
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

        jitterBuffer.reset()
        fecEncoder.reset()
        uplinkSeq.set(0L)

        _uiState.update {
            it.copy(
                status = ConnectionStatus.CONNECTED,
                sessionId = ack.sessionId,
                serverName = ack.serverName,
                lastError = null
            )
        }
        updateNotification()

        // Send initial control state and, in UDP mode, a registration probe packet.
        sendControlStateLocked(mux)
        if (activeTransport == WireConstants.TRANSPORT_UDP && udpSocket != null) {
            sendUdpRegistrationProbe(udpSocket)
        }

        reconfigureAudioPaths()

        val pingJob = serviceScope.launch {
            runPingAndStatsLoop(mux)
        }
        val udpRxJob = if (activeTransport == WireConstants.TRANSPORT_UDP && udpSocket != null) {
            serviceScope.launch {
                runUdpReceiveLoop(udpSocket)
            }
        } else {
            null
        }

        try {
            while (wantConnected.get() && serviceScope.isActive) {
                val frame = mux.readFrame() ?: throw IOException("Server closed TCP stream")
                when (frame) {
                    is TcpFrame.Control -> handleControlFrame(frame.frame)
                    is TcpFrame.Audio -> handleDownlinkPacket(frame.packet)
                }
            }
        } finally {
            pingJob.cancel()
            udpRxJob?.cancel()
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

    private suspend fun runPingAndStatsLoop(mux: TcpStreamMux) {
        var tick = 0
        while (wantConnected.get() && serviceScope.isActive) {
            delay(500L)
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
                    val s = _uiState.value
                    val stats = StatsPayload(
                        rttMs = s.rttMs,
                        uplinkLossPct = s.uplinkLossPct,
                        uplinkJitterMs = s.uplinkJitterMs,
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
                break
            }
        }
    }

    private fun runUdpReceiveLoop(udpSocket: UdpAudioSocket) {
        val buf = ByteArray(WireConstants.AUDIO_HEADER_SIZE + WireConstants.MAX_AUDIO_PAYLOAD_LEN)
        while (wantConnected.get() && !udpSocket.socket.isClosed) {
            try {
                val packet = udpSocket.receive(buf) ?: continue
                handleDownlinkPacket(packet)
            } catch (_: Exception) {
                if (!wantConnected.get() || udpSocket.socket.isClosed) break
            }
        }
    }

    private fun handleControlFrame(frame: ControlFrame) {
        when (frame.type) {
            WireConstants.TYPE_PONG -> {
                val pong = PingPongPayload.fromJson(frame.payload)
                if (pong.clientTsUs > 0L) {
                    val rttMs = ((nowMonotonicUs() - pong.clientTsUs).coerceAtLeast(0L)) / 1000.0
                    _uiState.update { it.copy(rttMs = rttMs) }
                }
            }

            WireConstants.TYPE_PING -> {
                val ping = PingPongPayload.fromJson(frame.payload)
                val pong = PingPongPayload(clientTsUs = ping.clientTsUs, serverTsUs = nowEpochUs())
                val mux = activeMux ?: return
                serviceScope.launch {
                    runCatching {
                        mux.writeControl(
                            ControlFrame(
                                type = WireConstants.TYPE_PONG,
                                seq = controlSeq.getAndIncrement(),
                                tsUs = nowEpochUs(),
                                payload = pong.toJson()
                            )
                        )
                    }
                }
            }

            WireConstants.TYPE_STATS -> {
                val stats = StatsPayload.fromJson(frame.payload)
                _uiState.update {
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
                    reconfigureAudioPaths()
                }
                updateNotification()
            }
        }
    }

    private fun handleDownlinkPacket(packet: AudioPacket) {
        if (!packet.isDownlink) return
        if (activeSessionId != 0L && packet.sessionId != 0L && packet.sessionId != activeSessionId) {
            return
        }
        if (!_uiState.value.speakerEnabled) return
        jitterBuffer.pushPacket(packet)
    }

    private fun reconfigureAudioPaths() {
        val state = _uiState.value
        audioEngine.micMuted = state.micMuted
        audioEngine.speakerMuted = state.speakerMuted
        audioEngine.micGainDb = state.micGainDb
        audioEngine.speakerVolume = state.speakerVolume

        audioEngine.stopAll()

        if (state.speakerEnabled) {
            jitterBuffer.reset()
            audioEngine.startPlayback(micActive = state.micEnabled) {
                jitterBuffer.popFrame()
            }
        }

        if (state.micEnabled && hasRecordAudioPermission()) {
            fecEncoder.reset()
            audioEngine.startCapture(speakerActive = state.speakerEnabled) { pcmBytes, _ ->
                sendUplinkAudioFrame(pcmBytes)
            }
        }

        _uiState.update {
            it.copy(
                headsetConnected = audioEngine.headsetConnected,
                aecActive = audioEngine.aecActive
            )
        }
    }

    private fun sendUplinkAudioFrame(pcm16Le: ByteArray) {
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
            val mux = activeMux ?: return
            runCatching { mux.writeAudio(packet) }
        } else {
            val udp = activeUdpSocket ?: return
            val addr = activeServerAddr ?: return
            runCatching { udp.send(packet, addr, activeServerUdpPort) }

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
                runCatching { udp.send(fecPacket, addr, activeServerUdpPort) }
            }
        }
    }

    private fun sendControlStateAsync() {
        val mux = activeMux ?: return
        serviceScope.launch {
            runCatching { sendControlStateLocked(mux) }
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
                _uiState.update {
                    it.copy(
                        uplinkRms = audioEngine.uplinkRms,
                        downlinkRms = audioEngine.downlinkRms,
                        downlinkLossPct = jb.lossPct,
                        downlinkJitterMs = jb.jitterMs,
                        jitterTargetMs = jb.targetDelayMs,
                        headsetConnected = audioEngine.headsetConnected,
                        aecActive = audioEngine.aecActive
                    )
                }
            }
        }
    }

    private fun closeTransport() {
        activeMux = null
        try {
            activeSocket?.close()
        } catch (_: Exception) {
        }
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
        ServiceCompat.startForeground(this, NOTIFICATION_ID, notification, fgsType)
    }

    private fun updateNotification() {
        if (!wantConnected.get()) return
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        nm.notify(NOTIFICATION_ID, buildNotification())
    }

    private fun buildNotification(): Notification {
        val s = _uiState.value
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

        val statusTitle = when (s.status) {
            ConnectionStatus.CONNECTED -> "Connected to ${s.serverName.ifBlank { s.host }}"
            ConnectionStatus.CONNECTING -> "Connecting to ${s.host}..."
            ConnectionStatus.RECONNECTING -> "Reconnecting to ${s.host}..."
            ConnectionStatus.DISCONNECTED -> "VoxRelay Idle"
        }

        val transportLabel = if (s.mode == ConnectionMode.USB_TCP) "USB TCP" else "Wi-Fi UDP"
        val micLabel = when {
            !s.micEnabled -> "Mic Off"
            s.micMuted -> "Mic Muted"
            else -> "Mic Live"
        }
        val spkLabel = if (s.speakerEnabled && !s.speakerMuted) "Spk Live" else "Spk Off"
        val contentText = "$transportLabel • $micLabel • $spkLabel • RTT ${"%.1f".format(s.rttMs)} ms"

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

        const val ACTION_CONNECT = "tech.acam.voxrelay.action.CONNECT"
        const val ACTION_DISCONNECT = "tech.acam.voxrelay.action.DISCONNECT"
        const val ACTION_TOGGLE_MIC_MUTE = "tech.acam.voxrelay.action.TOGGLE_MIC_MUTE"

        const val EXTRA_MODE = "extra_mode"
        const val EXTRA_HOST = "extra_host"
        const val EXTRA_PORT = "extra_port"

        private val _uiState = MutableStateFlow(RelayUiState())
        val uiState: StateFlow<RelayUiState> = _uiState.asStateFlow()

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
            _uiState.update {
                it.copy(
                    mode = mode,
                    host = if (mode == ConnectionMode.USB_TCP) "127.0.0.1" else it.host
                )
            }
        }

        fun setHost(host: String) {
            _uiState.update { it.copy(host = host) }
        }

        fun setPort(port: Int) {
            _uiState.update { it.copy(tcpPort = port) }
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

        fun setMicGainDb(gainDb: Float) {
            val inst = instance
            if (inst != null) inst.updateMicGainDb(gainDb)
            else _uiState.update { it.copy(micGainDb = gainDb.coerceIn(-12f, 18f)) }
        }

        fun setSpeakerVolume(volume: Float) {
            val inst = instance
            if (inst != null) inst.updateSpeakerVolume(volume)
            else _uiState.update { it.copy(speakerVolume = volume.coerceIn(0f, 1.5f)) }
        }
    }
}

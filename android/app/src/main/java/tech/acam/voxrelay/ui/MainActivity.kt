package tech.acam.voxrelay.ui

import android.Manifest
import android.content.pm.PackageManager
import android.os.Build
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.animation.core.tween
import androidx.compose.foundation.background
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.rounded.Bluetooth
import androidx.compose.material.icons.rounded.Computer
import androidx.compose.material.icons.rounded.Headphones
import androidx.compose.material.icons.rounded.Mic
import androidx.compose.material.icons.rounded.MicOff
import androidx.compose.material.icons.rounded.PhoneAndroid
import androidx.compose.material.icons.rounded.Refresh
import androidx.compose.material.icons.rounded.Search
import androidx.compose.material.icons.rounded.Usb
import androidx.compose.material.icons.rounded.VolumeOff
import androidx.compose.material.icons.rounded.VolumeUp
import androidx.compose.material.icons.rounded.Wifi
import androidx.compose.material.icons.rounded.WifiTethering
import androidx.compose.material3.AssistChip
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.CardDefaults
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ElevatedCard
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.FilterChip
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Slider
import androidx.compose.material3.Surface
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TopAppBar
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.dynamicDarkColorScheme
import androidx.compose.material3.dynamicLightColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import androidx.core.content.ContextCompat
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LifecycleEventEffect
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import kotlinx.coroutines.launch
import tech.acam.voxrelay.protocol.WireConstants
import tech.acam.voxrelay.service.ConnectionMode
import tech.acam.voxrelay.service.ConnectionStatus
import tech.acam.voxrelay.service.RelayUiState
import tech.acam.voxrelay.service.VoxRelayService
import tech.acam.voxrelay.transport.BluetoothHelper
import tech.acam.voxrelay.transport.DiscoveredServer
import tech.acam.voxrelay.transport.PairedBluetoothDevice
import tech.acam.voxrelay.transport.WifiDirectHelper
import tech.acam.voxrelay.transport.discoverServersOnLan
import kotlin.math.log10
import kotlin.math.roundToInt

class MainActivity : ComponentActivity() {
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()
        setContent {
            VoxRelayTheme {
                VoxRelayDashboard()
            }
        }
    }
}

@Composable
private fun VoxRelayTheme(content: @Composable () -> Unit) {
    val darkTheme = isSystemInDarkTheme()
    val context = LocalContext.current
    val colorScheme = when {
        Build.VERSION.SDK_INT >= Build.VERSION_CODES.S && darkTheme -> dynamicDarkColorScheme(context)
        Build.VERSION.SDK_INT >= Build.VERSION_CODES.S && !darkTheme -> dynamicLightColorScheme(context)
        darkTheme -> darkColorScheme()
        else -> lightColorScheme()
    }
    MaterialTheme(colorScheme = colorScheme, content = content)
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun VoxRelayDashboard() {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    // Collect ONLY low-frequency control/connection state here; 20 Hz telemetry is isolated in leaf composables.
    val state by VoxRelayService.uiState.collectAsStateWithLifecycle()

    var wifiHostInput by remember { mutableStateOf(state.wifiHost.ifBlank { "192.168.1.100" }) }
    var wifiDirectHostInput by remember { mutableStateOf(state.wifiDirectHost.ifBlank { "192.168.49.1" }) }
    var portInput by remember { mutableStateOf(state.tcpPort.toString()) }
    var pendingConnectAfterPermission by remember { mutableStateOf(false) }

    var isScanningLan by remember { mutableStateOf(false) }
    var discoveredServers by remember { mutableStateOf<List<DiscoveredServer>>(emptyList()) }
    var scanStatusText by remember { mutableStateOf<String?>(null) }

    var hasBtConnectPermission by remember { mutableStateOf(BluetoothHelper.hasConnectPermission(context)) }
    var pairedBtDevices by remember {
        mutableStateOf(
            if (BluetoothHelper.hasConnectPermission(context)) {
                BluetoothHelper.listPairedDevices(context)
            } else {
                emptyList()
            }
        )
    }
    var pendingBtConnectAfterPermission by remember { mutableStateOf(false) }

    fun checkAudioPermission(): Boolean {
        return ContextCompat.checkSelfPermission(
            context,
            Manifest.permission.RECORD_AUDIO
        ) == PackageManager.PERMISSION_GRANTED
    }

    var hasAudioPermission by remember { mutableStateOf(checkAudioPermission()) }

    fun refreshPairedBluetoothDevices() {
        val granted = BluetoothHelper.hasConnectPermission(context)
        hasBtConnectPermission = granted
        pairedBtDevices = if (granted) {
            BluetoothHelper.listPairedDevices(context)
        } else {
            emptyList()
        }
    }

    fun triggerConnect() {
        val port = portInput.toIntOrNull()?.coerceIn(1, 65535)
            ?: WireConstants.DEFAULT_TCP_PORT
        when (state.mode) {
            ConnectionMode.USB_TCP -> {
                VoxRelayService.setError(null)
                VoxRelayService.connect(context, ConnectionMode.USB_TCP, "127.0.0.1", port)
            }

            ConnectionMode.WIFI_UDP -> {
                val host = wifiHostInput.trim().ifBlank { "192.168.1.100" }
                VoxRelayService.setError(null)
                VoxRelayService.connect(context, ConnectionMode.WIFI_UDP, host, port)
            }

            ConnectionMode.WIFI_DIRECT -> {
                val host = wifiDirectHostInput.trim().ifBlank { "192.168.49.1" }
                VoxRelayService.setError(null)
                VoxRelayService.connect(context, ConnectionMode.WIFI_DIRECT, host, port)
            }

            ConnectionMode.BLUETOOTH -> {
                val addr = state.bluetoothDeviceAddress.trim()
                if (addr.isEmpty()) {
                    VoxRelayService.setError("Select a paired Bluetooth PC before connecting.")
                    return
                }
                VoxRelayService.setError(null)
                VoxRelayService.connect(context, ConnectionMode.BLUETOOTH, addr, port)
            }
        }
    }

    val permissionLauncher = rememberLauncherForActivityResult(
        contract = ActivityResultContracts.RequestMultiplePermissions()
    ) { results ->
        val granted = results[Manifest.permission.RECORD_AUDIO] == true || checkAudioPermission()
        val wasGrantedBefore = hasAudioPermission
        hasAudioPermission = granted
        if (granted && !wasGrantedBefore) {
            VoxRelayService.onAudioPermissionGranted()
        }
        if (pendingConnectAfterPermission) {
            pendingConnectAfterPermission = false
            if (granted) {
                triggerConnect()
            } else {
                VoxRelayService.setError(
                    "Microphone permission is required while Mobile Mic is enabled. " +
                        "Grant permission or disable Mobile Mic for speaker-only mode."
                )
            }
        }
    }

    val bluetoothPermissionLauncher = rememberLauncherForActivityResult(
        contract = ActivityResultContracts.RequestMultiplePermissions()
    ) { _ ->
        refreshPairedBluetoothDevices()
        if (pendingBtConnectAfterPermission) {
            pendingBtConnectAfterPermission = false
            if (hasBtConnectPermission) {
                triggerConnect()
            } else {
                VoxRelayService.setError("Bluetooth permission (BLUETOOTH_CONNECT) is required for Bluetooth mode.")
            }
        }
    }

    fun requestBluetoothPermissions(connectAfter: Boolean = false) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            pendingBtConnectAfterPermission = connectAfter
            bluetoothPermissionLauncher.launch(
                arrayOf(
                    Manifest.permission.BLUETOOTH_CONNECT,
                    Manifest.permission.BLUETOOTH_SCAN
                )
            )
        } else {
            refreshPairedBluetoothDevices()
            if (connectAfter) triggerConnect()
        }
    }

    fun startLanAndP2pScan() {
        if (isScanningLan) return
        scope.launch {
            isScanningLan = true
            scanStatusText = "Scanning LAN & Wi-Fi Direct..."
            try {
                val groupOwnerIp = WifiDirectHelper.queryGroupOwnerIp(context)
                if (state.mode == ConnectionMode.WIFI_DIRECT && WifiDirectHelper.hasWifiDirectPermission(context)) {
                    WifiDirectHelper.triggerDiscoverPeers(context)
                }
                val extraTargets = if (!groupOwnerIp.isNullOrBlank()) listOf(groupOwnerIp) else emptyList()
                val results = discoverServersOnLan(timeoutMs = 1200L, extraTargets = extraTargets)
                discoveredServers = results

                if (results.isNotEmpty()) {
                    scanStatusText = "Found ${results.size} PC${if (results.size == 1) "" else "s"} — tap to fill."
                } else if (!groupOwnerIp.isNullOrBlank() && state.mode == ConnectionMode.WIFI_DIRECT) {
                    wifiDirectHostInput = groupOwnerIp
                    VoxRelayService.setWifiDirectHost(groupOwnerIp)
                    scanStatusText = "Wi-Fi Direct Group Owner detected: $groupOwnerIp"
                } else {
                    scanStatusText = "No VoxRelay PC found. Make sure VoxRelay Desktop is running."
                }
            } finally {
                isScanningLan = false
            }
        }
    }

    // Refresh RECORD_AUDIO & Bluetooth permission states whenever the activity resumes.
    LifecycleEventEffect(Lifecycle.Event.ON_RESUME) {
        val granted = checkAudioPermission()
        if (granted && !hasAudioPermission) {
            VoxRelayService.onAudioPermissionGranted()
        }
        hasAudioPermission = granted
        refreshPairedBluetoothDevices()
    }

    LaunchedEffect(state.mode) {
        if (state.mode == ConnectionMode.BLUETOOTH) {
            if (BluetoothHelper.hasConnectPermission(context)) {
                refreshPairedBluetoothDevices()
            } else if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
                requestBluetoothPermissions(connectAfter = false)
            }
        }
    }

    LaunchedEffect(Unit) {
        val needed = buildList {
            if (!hasAudioPermission) add(Manifest.permission.RECORD_AUDIO)
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU &&
                ContextCompat.checkSelfPermission(
                    context,
                    Manifest.permission.POST_NOTIFICATIONS
                ) != PackageManager.PERMISSION_GRANTED
            ) {
                add(Manifest.permission.POST_NOTIFICATIONS)
            }
        }
        if (needed.isNotEmpty()) {
            permissionLauncher.launch(needed.toTypedArray())
        }
    }

    val isActive = state.status != ConnectionStatus.DISCONNECTED

    Scaffold(
        topBar = {
            TopAppBar(
                title = {
                    Column {
                        Text("VoxRelay", fontWeight = FontWeight.SemiBold)
                        Text(
                            text = if (state.serverName.isNotBlank() && state.status == ConnectionStatus.CONNECTED) {
                                "Paired with ${state.serverName}"
                            } else {
                                "Full-Duplex Low-Latency Audio"
                            },
                            style = MaterialTheme.typography.labelMedium,
                            color = MaterialTheme.colorScheme.onSurfaceVariant
                        )
                    }
                },
                actions = {
                    StatusBadge(status = state.status)
                    Spacer(Modifier.width(12.dp))
                }
            )
        }
    ) { innerPadding ->
        Column(
            modifier = Modifier
                .fillMaxSize()
                .padding(innerPadding)
                .verticalScroll(rememberScrollState())
                .padding(horizontal = 16.dp, vertical = 12.dp),
            verticalArrangement = Arrangement.spacedBy(14.dp)
        ) {
            if (!hasAudioPermission) {
                PermissionWarningCard(
                    onRequest = {
                        val perms = buildList {
                            add(Manifest.permission.RECORD_AUDIO)
                            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
                                add(Manifest.permission.POST_NOTIFICATIONS)
                            }
                        }
                        permissionLauncher.launch(perms.toTypedArray())
                    }
                )
            }

            ConnectionCard(
                state = state,
                wifiHostInput = wifiHostInput,
                wifiDirectHostInput = wifiDirectHostInput,
                portInput = portInput,
                enabled = !isActive,
                isScanningLan = isScanningLan,
                discoveredServers = discoveredServers,
                scanStatusText = scanStatusText,
                hasBtConnectPermission = hasBtConnectPermission,
                pairedBtDevices = pairedBtDevices,
                onModeSelected = { mode ->
                    VoxRelayService.setError(null)
                    VoxRelayService.setMode(mode)
                },
                onWifiHostChanged = {
                    wifiHostInput = it
                    VoxRelayService.setWifiHost(it)
                },
                onWifiDirectHostChanged = {
                    wifiDirectHostInput = it
                    VoxRelayService.setWifiDirectHost(it)
                },
                onPortChanged = {
                    portInput = it.filter { ch -> ch.isDigit() }.take(5)
                    val parsed = portInput.toIntOrNull()
                    if (parsed != null && parsed in 1..65535) {
                        VoxRelayService.setPort(parsed)
                    }
                },
                onScanLanClick = { startLanAndP2pScan() },
                onServerSelected = { server ->
                    if (state.mode == ConnectionMode.WIFI_DIRECT) {
                        wifiDirectHostInput = server.host
                        VoxRelayService.setWifiDirectHost(server.host)
                    } else {
                        wifiHostInput = server.host
                        VoxRelayService.setWifiHost(server.host)
                    }
                    portInput = server.tcpPort.toString()
                    VoxRelayService.setPort(server.tcpPort)
                    VoxRelayService.setError(null)
                },
                onRefreshBluetoothClick = {
                    if (BluetoothHelper.hasConnectPermission(context)) {
                        refreshPairedBluetoothDevices()
                    } else {
                        requestBluetoothPermissions(connectAfter = false)
                    }
                },
                onBluetoothDeviceSelected = { device ->
                    VoxRelayService.setBluetoothDevice(device.address, device.name)
                    VoxRelayService.setError(null)
                },
                onConnectClick = {
                    if (isActive) {
                        pendingConnectAfterPermission = false
                        pendingBtConnectAfterPermission = false
                        VoxRelayService.disconnect(context)
                    } else if (state.mode == ConnectionMode.BLUETOOTH && !BluetoothHelper.hasConnectPermission(context)) {
                        requestBluetoothPermissions(connectAfter = true)
                    } else if (state.micEnabled && !hasAudioPermission) {
                        pendingConnectAfterPermission = true
                        val perms = buildList {
                            add(Manifest.permission.RECORD_AUDIO)
                            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU &&
                                ContextCompat.checkSelfPermission(
                                    context,
                                    Manifest.permission.POST_NOTIFICATIONS
                                ) != PackageManager.PERMISSION_GRANTED
                            ) {
                                add(Manifest.permission.POST_NOTIFICATIONS)
                            }
                        }
                        permissionLauncher.launch(perms.toTypedArray())
                    } else {
                        triggerConnect()
                    }
                }
            )

            AudioRoutingCard(state = state)

            TelemetryCard(sessionId = state.sessionId)

            if (!state.lastError.isNullOrBlank()) {
                Surface(
                    color = MaterialTheme.colorScheme.errorContainer,
                    shape = RoundedCornerShape(12.dp),
                    modifier = Modifier.fillMaxWidth()
                ) {
                    Text(
                        text = state.lastError ?: "",
                        color = MaterialTheme.colorScheme.onErrorContainer,
                        style = MaterialTheme.typography.bodySmall,
                        modifier = Modifier.padding(12.dp)
                    )
                }
            }

            Spacer(Modifier.height(12.dp))
        }
    }
}

@Composable
private fun StatusBadge(status: ConnectionStatus) {
    val (label, dotColor) = when (status) {
        ConnectionStatus.CONNECTED -> "Connected" to Color(0xFF2E7D32)
        ConnectionStatus.CONNECTING -> "Connecting" to Color(0xFFED6C02)
        ConnectionStatus.RECONNECTING -> "Reconnecting" to Color(0xFFED6C02)
        ConnectionStatus.DISCONNECTED -> "Offline" to Color(0xFF757575)
    }
    Surface(
        shape = RoundedCornerShape(50),
        color = MaterialTheme.colorScheme.surfaceVariant
    ) {
        Row(
            verticalAlignment = Alignment.CenterVertically,
            modifier = Modifier.padding(horizontal = 10.dp, vertical = 5.dp)
        ) {
            Box(
                modifier = Modifier
                    .size(8.dp)
                    .clip(CircleShape)
                    .background(dotColor)
            )
            Spacer(Modifier.width(6.dp))
            Text(label, style = MaterialTheme.typography.labelMedium)
        }
    }
}

@Composable
private fun PermissionWarningCard(onRequest: () -> Unit) {
    ElevatedCard(
        colors = CardDefaults.elevatedCardColors(
            containerColor = MaterialTheme.colorScheme.tertiaryContainer
        ),
        modifier = Modifier.fillMaxWidth()
    ) {
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .padding(14.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.SpaceBetween
        ) {
            Column(modifier = Modifier.weight(1f)) {
                Text(
                    text = "Microphone permission required",
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold
                )
                Text(
                    text = "Grant RECORD_AUDIO to stream Mobile Mic to PC.",
                    style = MaterialTheme.typography.bodySmall
                )
            }
            Spacer(Modifier.width(12.dp))
            Button(onClick = onRequest) {
                Text("Grant")
            }
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun ConnectionCard(
    state: RelayUiState,
    wifiHostInput: String,
    wifiDirectHostInput: String,
    portInput: String,
    enabled: Boolean,
    isScanningLan: Boolean,
    discoveredServers: List<DiscoveredServer>,
    scanStatusText: String?,
    hasBtConnectPermission: Boolean,
    pairedBtDevices: List<PairedBluetoothDevice>,
    onModeSelected: (ConnectionMode) -> Unit,
    onWifiHostChanged: (String) -> Unit,
    onWifiDirectHostChanged: (String) -> Unit,
    onPortChanged: (String) -> Unit,
    onScanLanClick: () -> Unit,
    onServerSelected: (DiscoveredServer) -> Unit,
    onRefreshBluetoothClick: () -> Unit,
    onBluetoothDeviceSelected: (PairedBluetoothDevice) -> Unit,
    onConnectClick: () -> Unit
) {
    val isActive = state.status != ConnectionStatus.DISCONNECTED

    ElevatedCard(modifier = Modifier.fillMaxWidth()) {
        Column(
            modifier = Modifier.padding(16.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp)
        ) {
            Text(
                text = "Connection",
                style = MaterialTheme.typography.titleMedium,
                fontWeight = FontWeight.SemiBold
            )

            // 4 compact transport mode chips: Wi-Fi, Wi-Fi Direct, Bluetooth, USB.
            FlowRow(
                horizontalArrangement = Arrangement.spacedBy(8.dp),
                verticalArrangement = Arrangement.spacedBy(4.dp)
            ) {
                FilterChip(
                    selected = state.mode == ConnectionMode.WIFI_UDP,
                    onClick = { if (enabled) onModeSelected(ConnectionMode.WIFI_UDP) },
                    enabled = enabled,
                    label = { Text("Wi-Fi") },
                    leadingIcon = {
                        Icon(
                            imageVector = Icons.Rounded.Wifi,
                            contentDescription = null,
                            modifier = Modifier.size(18.dp)
                        )
                    }
                )
                FilterChip(
                    selected = state.mode == ConnectionMode.WIFI_DIRECT,
                    onClick = { if (enabled) onModeSelected(ConnectionMode.WIFI_DIRECT) },
                    enabled = enabled,
                    label = { Text("Wi-Fi Direct") },
                    leadingIcon = {
                        Icon(
                            imageVector = Icons.Rounded.WifiTethering,
                            contentDescription = null,
                            modifier = Modifier.size(18.dp)
                        )
                    }
                )
                FilterChip(
                    selected = state.mode == ConnectionMode.BLUETOOTH,
                    onClick = { if (enabled) onModeSelected(ConnectionMode.BLUETOOTH) },
                    enabled = enabled,
                    label = { Text("Bluetooth") },
                    leadingIcon = {
                        Icon(
                            imageVector = Icons.Rounded.Bluetooth,
                            contentDescription = null,
                            modifier = Modifier.size(18.dp)
                        )
                    }
                )
                FilterChip(
                    selected = state.mode == ConnectionMode.USB_TCP,
                    onClick = { if (enabled) onModeSelected(ConnectionMode.USB_TCP) },
                    enabled = enabled,
                    label = { Text("USB") },
                    leadingIcon = {
                        Icon(
                            imageVector = Icons.Rounded.Usb,
                            contentDescription = null,
                            modifier = Modifier.size(18.dp)
                        )
                    }
                )
            }

            when (state.mode) {
                ConnectionMode.WIFI_UDP, ConnectionMode.WIFI_DIRECT -> {
                    val isDirect = state.mode == ConnectionMode.WIFI_DIRECT
                    Row(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                        OutlinedTextField(
                            value = if (isDirect) wifiDirectHostInput else wifiHostInput,
                            onValueChange = if (isDirect) onWifiDirectHostChanged else onWifiHostChanged,
                            enabled = enabled,
                            label = { Text(if (isDirect) "P2P / Hotspot IP" else "PC Host / IP") },
                            singleLine = true,
                            modifier = Modifier.weight(2f)
                        )
                        OutlinedTextField(
                            value = portInput,
                            onValueChange = onPortChanged,
                            enabled = enabled,
                            label = { Text("Port") },
                            singleLine = true,
                            keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number),
                            modifier = Modifier.weight(1f)
                        )
                    }

                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(10.dp)
                    ) {
                        OutlinedButton(
                            onClick = onScanLanClick,
                            enabled = enabled && !isScanningLan
                        ) {
                            if (isScanningLan) {
                                CircularProgressIndicator(
                                    modifier = Modifier.size(16.dp),
                                    strokeWidth = 2.dp
                                )
                                Spacer(Modifier.width(8.dp))
                                Text("Scanning...")
                            } else {
                                Icon(
                                    imageVector = Icons.Rounded.Search,
                                    contentDescription = null,
                                    modifier = Modifier.size(18.dp)
                                )
                                Spacer(Modifier.width(6.dp))
                                Text("Scan PC")
                            }
                        }

                        if (!scanStatusText.isNullOrBlank()) {
                            Text(
                                text = scanStatusText,
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                modifier = Modifier.weight(1f)
                            )
                        }
                    }

                    if (discoveredServers.isNotEmpty()) {
                        FlowRow(
                            horizontalArrangement = Arrangement.spacedBy(8.dp),
                            verticalArrangement = Arrangement.spacedBy(4.dp)
                        ) {
                            discoveredServers.forEach { server ->
                                AssistChip(
                                    onClick = { if (enabled) onServerSelected(server) },
                                    enabled = enabled,
                                    label = { Text("${server.hostname} (${server.host})") },
                                    leadingIcon = {
                                        Icon(
                                            imageVector = Icons.Rounded.Computer,
                                            contentDescription = null,
                                            modifier = Modifier.size(16.dp)
                                        )
                                    }
                                )
                            }
                        }
                    }

                    if (isDirect) {
                        Text(
                            text = "Connect via Wi-Fi Direct or Windows Mobile Hotspot (192.168.49.1 / 192.168.137.1), then tap Scan PC.",
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant
                        )
                    }
                }

                ConnectionMode.BLUETOOTH -> {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(10.dp)
                    ) {
                        OutlinedButton(
                            onClick = onRefreshBluetoothClick,
                            enabled = enabled
                        ) {
                            Icon(
                                imageVector = Icons.Rounded.Refresh,
                                contentDescription = null,
                                modifier = Modifier.size(18.dp)
                            )
                            Spacer(Modifier.width(6.dp))
                            Text(
                                if (hasBtConnectPermission) "Refresh Paired PCs" else "Grant Bluetooth Access"
                            )
                        }
                    }

                    if (!hasBtConnectPermission) {
                        Text(
                            text = "Bluetooth permission is needed to list paired PCs and connect via RFCOMM.",
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant
                        )
                    } else if (pairedBtDevices.isEmpty()) {
                        Text(
                            text = "No paired Bluetooth devices found. Pair your PC in Android Bluetooth Settings, then tap Refresh Paired PCs.",
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant
                        )
                    } else {
                        FlowRow(
                            horizontalArrangement = Arrangement.spacedBy(8.dp),
                            verticalArrangement = Arrangement.spacedBy(4.dp)
                        ) {
                            pairedBtDevices.forEach { device ->
                                val selected = state.bluetoothDeviceAddress.equals(device.address, ignoreCase = true)
                                FilterChip(
                                    selected = selected,
                                    onClick = { if (enabled) onBluetoothDeviceSelected(device) },
                                    enabled = enabled,
                                    label = { Text(device.name) },
                                    leadingIcon = {
                                        Icon(
                                            imageVector = Icons.Rounded.Bluetooth,
                                            contentDescription = null,
                                            modifier = Modifier.size(16.dp)
                                        )
                                    }
                                )
                            }
                        }
                    }

                    Text(
                        text = "Bluetooth Classic RFCOMM \u2022 48 kHz Mono Speaker + Mono Mic (no Wi-Fi required).",
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant
                    )
                }

                ConnectionMode.USB_TCP -> {
                    Row(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                        OutlinedTextField(
                            value = "127.0.0.1",
                            onValueChange = {},
                            enabled = false,
                            label = { Text("PC Host / IP") },
                            singleLine = true,
                            modifier = Modifier.weight(2f)
                        )
                        OutlinedTextField(
                            value = portInput,
                            onValueChange = onPortChanged,
                            enabled = enabled,
                            label = { Text("Port") },
                            singleLine = true,
                            keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number),
                            modifier = Modifier.weight(1f)
                        )
                    }

                    Text(
                        text = "Run on PC: adb reverse tcp:${portInput.ifBlank { "19554" }} tcp:${portInput.ifBlank { "19554" }}",
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant
                    )
                }
            }

            Button(
                onClick = onConnectClick,
                colors = if (isActive) {
                    ButtonDefaults.buttonColors(
                        containerColor = MaterialTheme.colorScheme.error,
                        contentColor = MaterialTheme.colorScheme.onError
                    )
                } else {
                    ButtonDefaults.buttonColors()
                },
                modifier = Modifier.fillMaxWidth()
            ) {
                Text(if (isActive) "Disconnect" else "Connect")
            }
        }
    }
}

@Composable
private fun AudioRoutingCard(state: RelayUiState) {
    ElevatedCard(modifier = Modifier.fillMaxWidth()) {
        Column(
            modifier = Modifier.padding(16.dp),
            verticalArrangement = Arrangement.spacedBy(14.dp)
        ) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically
            ) {
                Text(
                    text = "Full-Duplex Audio",
                    style = MaterialTheme.typography.titleMedium,
                    fontWeight = FontWeight.SemiBold
                )
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Icon(
                        imageVector = if (state.headsetConnected) Icons.Rounded.Headphones else Icons.Rounded.PhoneAndroid,
                        contentDescription = null,
                        modifier = Modifier.size(16.dp),
                        tint = MaterialTheme.colorScheme.primary
                    )
                    Spacer(Modifier.width(4.dp))
                    Text(
                        text = when {
                            state.headsetConnected -> "Headset (Raw MIC)"
                            state.aecActive -> "Speaker + HW AEC"
                            else -> "Speakerphone"
                        },
                        style = MaterialTheme.typography.labelMedium,
                        color = MaterialTheme.colorScheme.primary
                    )
                }
            }

            // Uplink: Mobile Mic -> PC
            Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.SpaceBetween
                ) {
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        IconButton(onClick = { VoxRelayService.setMicMuted(!state.micMuted) }) {
                            Icon(
                                imageVector = if (state.micMuted || !state.micEnabled) {
                                    Icons.Rounded.MicOff
                                } else {
                                    Icons.Rounded.Mic
                                },
                                contentDescription = "Toggle Mic Mute",
                                tint = if (state.micMuted) {
                                    MaterialTheme.colorScheme.error
                                } else {
                                    MaterialTheme.colorScheme.primary
                                }
                            )
                        }
                        Column {
                            Text(
                                text = "Mobile Mic \u2192 PC",
                                style = MaterialTheme.typography.bodyLarge,
                                fontWeight = FontWeight.Medium
                            )
                            Text(
                                text = "48 kHz Mono \u2022 Gain ${"%+.1f".format(state.micGainDb)} dB",
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant
                            )
                        }
                    }
                    Switch(
                        checked = state.micEnabled,
                        onCheckedChange = { VoxRelayService.setMicEnabled(it) }
                    )
                }

                UplinkLevelMeter(active = state.micEnabled && !state.micMuted)

                Slider(
                    value = state.micGainDb,
                    onValueChange = { VoxRelayService.setMicGainDb(it, sendControl = false) },
                    onValueChangeFinished = { VoxRelayService.syncControlState() },
                    valueRange = -12f..18f,
                    enabled = state.micEnabled
                )
            }

            // Downlink: PC -> Mobile Speaker
            Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.SpaceBetween
                ) {
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        IconButton(onClick = { VoxRelayService.setSpeakerMuted(!state.speakerMuted) }) {
                            Icon(
                                imageVector = if (state.speakerMuted || !state.speakerEnabled) {
                                    Icons.Rounded.VolumeOff
                                } else {
                                    Icons.Rounded.VolumeUp
                                },
                                contentDescription = "Toggle Speaker Mute",
                                tint = if (state.speakerMuted) {
                                    MaterialTheme.colorScheme.error
                                } else {
                                    MaterialTheme.colorScheme.primary
                                }
                            )
                        }
                        Column {
                            Text(
                                text = "PC \u2192 Mobile Speaker",
                                style = MaterialTheme.typography.bodyLarge,
                                fontWeight = FontWeight.Medium
                            )
                            Text(
                                text = if (state.mode == ConnectionMode.BLUETOOTH) {
                                    "48 kHz Mono \u2022 Volume ${(state.speakerVolume * 100f).roundToInt()}%"
                                } else {
                                    "48 kHz Stereo \u2022 Volume ${(state.speakerVolume * 100f).roundToInt()}%"
                                },
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant
                            )
                        }
                    }
                    Switch(
                        checked = state.speakerEnabled,
                        onCheckedChange = { VoxRelayService.setSpeakerEnabled(it) }
                    )
                }

                DownlinkLevelMeter(active = state.speakerEnabled && !state.speakerMuted)

                Slider(
                    value = state.speakerVolume,
                    onValueChange = { VoxRelayService.setSpeakerVolume(it, sendControl = false) },
                    onValueChangeFinished = { VoxRelayService.syncControlState() },
                    valueRange = 0f..1.5f,
                    enabled = state.speakerEnabled
                )
            }
        }
    }
}

@Composable
private fun UplinkLevelMeter(active: Boolean) {
    val telemetry by VoxRelayService.telemetryState.collectAsStateWithLifecycle()
    RmsLevelBar(
        label = "Uplink Level",
        rms = telemetry.uplinkRms,
        active = active
    )
}

@Composable
private fun DownlinkLevelMeter(active: Boolean) {
    val telemetry by VoxRelayService.telemetryState.collectAsStateWithLifecycle()
    RmsLevelBar(
        label = "Downlink Level",
        rms = telemetry.downlinkRms,
        active = active
    )
}

@Composable
private fun RmsLevelBar(label: String, rms: Float, active: Boolean) {
    // Logarithmic dBFS scale (-60 dBFS floor to 0 dBFS full scale).
    val isSilent = !active || rms <= 1e-4f
    val dbfs = if (isSilent) -60f else (20f * log10(rms)).coerceIn(-60f, 0f)
    val target = if (isSilent) 0f else ((dbfs + 60f) / 60f).coerceIn(0f, 1f)
    val animated by animateFloatAsState(
        targetValue = target,
        animationSpec = tween(durationMillis = 60),
        label = "rms_dbfs_bar"
    )
    Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
        Row(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.SpaceBetween
        ) {
            Text(
                text = label,
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant
            )
            Text(
                text = if (isSilent) "-\u221E dBFS" else "${dbfs.roundToInt()} dBFS",
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant
            )
        }
        LinearProgressIndicator(
            progress = { animated },
            modifier = Modifier
                .fillMaxWidth()
                .height(8.dp)
                .clip(RoundedCornerShape(4.dp))
        )
    }
}

@Composable
private fun TelemetryCard(sessionId: Long) {
    // Isolated 20 Hz collection so only this card recomposes with live telemetry.
    val telemetry by VoxRelayService.telemetryState.collectAsStateWithLifecycle()

    ElevatedCard(modifier = Modifier.fillMaxWidth()) {
        Column(
            modifier = Modifier.padding(16.dp),
            verticalArrangement = Arrangement.spacedBy(10.dp)
        ) {
            Text(
                text = "Live Telemetry",
                style = MaterialTheme.typography.titleMedium,
                fontWeight = FontWeight.SemiBold
            )

            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween
            ) {
                MetricCell(
                    label = "RTT",
                    value = "${"%.1f".format(telemetry.rttMs)} ms",
                    modifier = Modifier.weight(1f)
                )
                MetricCell(
                    label = "Jitter Buffer",
                    value = "${telemetry.jitterTargetMs} ms",
                    modifier = Modifier.weight(1f)
                )
                MetricCell(
                    label = "Session",
                    value = if (sessionId != 0L) "#$sessionId" else "--",
                    modifier = Modifier.weight(1f)
                )
            }

            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween
            ) {
                MetricCell(
                    label = "Uplink Loss",
                    value = "${"%.2f".format(telemetry.uplinkLossPct)}%",
                    modifier = Modifier.weight(1f)
                )
                MetricCell(
                    label = "Downlink Loss",
                    value = "${"%.2f".format(telemetry.downlinkLossPct)}%",
                    modifier = Modifier.weight(1f)
                )
                MetricCell(
                    label = "DL Jitter",
                    value = "${"%.1f".format(telemetry.downlinkJitterMs)} ms",
                    modifier = Modifier.weight(1f)
                )
            }
        }
    }
}

@Composable
private fun MetricCell(label: String, value: String, modifier: Modifier = Modifier) {
    Column(modifier = modifier) {
        Text(
            text = label,
            style = MaterialTheme.typography.labelSmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant
        )
        Text(
            text = value,
            style = MaterialTheme.typography.bodyLarge,
            fontWeight = FontWeight.SemiBold
        )
    }
}

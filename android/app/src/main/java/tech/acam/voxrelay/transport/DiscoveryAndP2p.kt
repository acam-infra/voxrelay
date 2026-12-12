package tech.acam.voxrelay.transport

import android.Manifest
import android.annotation.SuppressLint
import android.bluetooth.BluetoothAdapter
import android.bluetooth.BluetoothManager
import android.bluetooth.BluetoothSocket
import android.content.Context
import android.content.pm.PackageManager
import android.net.wifi.p2p.WifiP2pManager
import android.os.Build
import android.os.Looper
import android.util.Log
import androidx.core.content.ContextCompat
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeoutOrNull
import org.json.JSONObject
import tech.acam.voxrelay.protocol.WireConstants
import java.io.IOException
import java.net.DatagramPacket
import java.net.DatagramSocket
import java.net.InetAddress
import java.net.NetworkInterface
import java.net.SocketTimeoutException
import java.nio.charset.StandardCharsets
import java.util.UUID
import kotlin.coroutines.resume

private const val TAG = "VoxRelayDiscovery"

data class DiscoveredServer(
    val host: String,
    val hostname: String,
    val tcpPort: Int = WireConstants.DEFAULT_TCP_PORT,
    val udpPort: Int = WireConstants.DEFAULT_UDP_PORT,
    val bluetoothSupported: Boolean = false
)

data class PairedBluetoothDevice(
    val name: String,
    val address: String
)

/**
 * Broadcasts `"VOXRELAY_DISCOVER"` to LAN broadcast (`255.255.255.255:19556`), interface subnet
 * broadcasts, Android Wi-Fi Direct Group Owner (`192.168.49.1:19556`), Windows Mobile Hotspot
 * (`192.168.137.1:19556`), and any [extraTargets], collecting all responding VoxRelay desktop
 * servers within [timeoutMs] (default 1.2 s).
 */
suspend fun discoverServersOnLan(
    timeoutMs: Long = 1200L,
    extraTargets: List<String> = emptyList()
): List<DiscoveredServer> = withContext(Dispatchers.IO) {
    val found = LinkedHashMap<String, DiscoveredServer>()
    val probeBytes = WireConstants.DISCOVERY_PROBE.toByteArray(StandardCharsets.UTF_8)

    val targets = LinkedHashSet<String>().apply {
        add("255.255.255.255")
        add("192.168.49.1")
        add("192.168.137.1")
        extraTargets.map { it.trim() }.filter { it.isNotEmpty() }.forEach { add(it) }
        runCatching {
            val interfaces = NetworkInterface.getNetworkInterfaces()
            while (interfaces != null && interfaces.hasMoreElements()) {
                val iface = interfaces.nextElement()
                if (!iface.isUp || iface.isLoopback) continue
                for (ifaceAddr in iface.interfaceAddresses) {
                    val bcast = ifaceAddr.broadcast?.hostAddress
                    if (!bcast.isNullOrBlank()) {
                        add(bcast)
                    }
                }
            }
        }
    }

    var socket: DatagramSocket? = null
    try {
        socket = DatagramSocket(0).apply {
            broadcast = true
            soTimeout = 150
        }

        fun sendProbes() {
            for (target in targets) {
                try {
                    val addr = InetAddress.getByName(target)
                    val packet = DatagramPacket(
                        probeBytes,
                        probeBytes.size,
                        addr,
                        WireConstants.DEFAULT_DISCOVERY_PORT
                    )
                    socket.send(packet)
                } catch (_: Exception) {
                    // Ignore unreachable subnets/targets (e.g., no Wi-Fi Direct group active).
                }
            }
        }

        val startNs = System.nanoTime()
        val deadlineNs = startNs + timeoutMs * 1_000_000L
        val secondProbeNs = startNs + (timeoutMs / 3L) * 1_000_000L
        var sentSecondProbe = false

        sendProbes()

        val recvBuf = ByteArray(2048)
        while (System.nanoTime() < deadlineNs) {
            if (!sentSecondProbe && System.nanoTime() >= secondProbeNs) {
                sentSecondProbe = true
                sendProbes()
            }
            val packet = DatagramPacket(recvBuf, recvBuf.size)
            try {
                socket.receive(packet)
                val text = String(packet.data, packet.offset, packet.length, StandardCharsets.UTF_8).trim()
                val json = runCatching { JSONObject(text) }.getOrNull() ?: continue
                if (json.optString("service") != "voxrelay") continue

                val host = packet.address?.hostAddress?.takeIf { it.isNotBlank() } ?: continue
                val hostname = json.optString("hostname", "").ifBlank { host }
                val tcpPort = json.optInt("tcp_port", WireConstants.DEFAULT_TCP_PORT).coerceIn(1, 65535)
                val udpPort = json.optInt("udp_port", WireConstants.DEFAULT_UDP_PORT).coerceIn(1, 65535)
                val bluetooth = json.optBoolean("bluetooth", false)

                found[host] = DiscoveredServer(
                    host = host,
                    hostname = hostname,
                    tcpPort = tcpPort,
                    udpPort = udpPort,
                    bluetoothSupported = bluetooth
                )
            } catch (_: SocketTimeoutException) {
                // Loop until deadlineNs elapses.
            } catch (_: Exception) {
                break
            }
        }
    } catch (e: Exception) {
        Log.w(TAG, "LAN/P2P discovery failed: ${e.message}")
    } finally {
        try {
            socket?.close()
        } catch (_: Exception) {
        }
    }

    found.values.toList()
}

/**
 * Safe wrapper around [WifiP2pManager] for querying the current Wi-Fi Direct Group Owner IP
 * (commonly `192.168.49.1`) and optionally triggering peer discovery.
 */
object WifiDirectHelper {

    fun requiredPermission(): String {
        return if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            Manifest.permission.NEARBY_WIFI_DEVICES
        } else {
            Manifest.permission.ACCESS_FINE_LOCATION
        }
    }

    fun hasWifiDirectPermission(context: Context): Boolean {
        return ContextCompat.checkSelfPermission(
            context,
            requiredPermission()
        ) == PackageManager.PERMISSION_GRANTED
    }

    /**
     * Queries [WifiP2pManager.requestConnectionInfo] and returns the Group Owner IPv4 address
     * if a Wi-Fi Direct group is currently formed, or null otherwise.
     */
    suspend fun queryGroupOwnerIp(context: Context, timeoutMs: Long = 1000L): String? {
        return try {
            val manager = context.applicationContext.getSystemService(Context.WIFI_P2P_SERVICE) as? WifiP2pManager
                ?: return null
            val channel = manager.initialize(context.applicationContext, Looper.getMainLooper(), null)
                ?: return null

            try {
                withTimeoutOrNull(timeoutMs) {
                    suspendCancellableCoroutine { cont ->
                        try {
                            manager.requestConnectionInfo(channel) { info ->
                                val ip = if (info != null && info.groupFormed) {
                                    info.groupOwnerAddress?.hostAddress
                                } else {
                                    null
                                }
                                if (cont.isActive) {
                                    cont.resume(ip)
                                }
                            }
                        } catch (_: SecurityException) {
                            if (cont.isActive) cont.resume(null)
                        } catch (_: Exception) {
                            if (cont.isActive) cont.resume(null)
                        }
                    }
                }
            } finally {
                closeChannelSafely(channel)
            }
        } catch (e: Exception) {
            Log.w(TAG, "Wi-Fi Direct connection info query failed: ${e.message}")
            null
        }
    }

    /**
     * Triggers [WifiP2pManager.discoverPeers] safely if the required Wi-Fi Direct permission
     * is granted.
     */
    @SuppressLint("MissingPermission")
    fun triggerDiscoverPeers(context: Context, onResult: ((Boolean) -> Unit)? = null) {
        if (!hasWifiDirectPermission(context)) {
            onResult?.invoke(false)
            return
        }
        try {
            val manager = context.applicationContext.getSystemService(Context.WIFI_P2P_SERVICE) as? WifiP2pManager
            if (manager == null) {
                onResult?.invoke(false)
                return
            }
            val channel = manager.initialize(context.applicationContext, Looper.getMainLooper(), null)
            if (channel == null) {
                onResult?.invoke(false)
                return
            }
            manager.discoverPeers(channel, object : WifiP2pManager.ActionListener {
                override fun onSuccess() {
                    closeChannelSafely(channel)
                    onResult?.invoke(true)
                }

                override fun onFailure(reason: Int) {
                    Log.w(TAG, "Wi-Fi Direct discoverPeers failed with code $reason")
                    closeChannelSafely(channel)
                    onResult?.invoke(false)
                }
            })
        } catch (e: Exception) {
            Log.w(TAG, "Wi-Fi Direct discoverPeers error: ${e.message}")
            onResult?.invoke(false)
        }
    }

    private fun closeChannelSafely(channel: WifiP2pManager.Channel) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O_MR1) {
            try {
                channel.close()
            } catch (_: Exception) {
            }
        }
    }
}

/**
 * Helper for listing paired Bluetooth Classic devices and connecting an RFCOMM [BluetoothSocket]
 * to the VoxRelay desktop service UUID (`7a520001-8c3e-4d9a-b1f2-6e4c8a9b0101`).
 */
object BluetoothHelper {

    val SERVICE_UUID: UUID = UUID.fromString(WireConstants.BLUETOOTH_SERVICE_UUID)

    fun hasConnectPermission(context: Context): Boolean {
        return if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            ContextCompat.checkSelfPermission(
                context,
                Manifest.permission.BLUETOOTH_CONNECT
            ) == PackageManager.PERMISSION_GRANTED
        } else {
            true
        }
    }

    fun hasScanPermission(context: Context): Boolean {
        return if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            ContextCompat.checkSelfPermission(
                context,
                Manifest.permission.BLUETOOTH_SCAN
            ) == PackageManager.PERMISSION_GRANTED
        } else {
            true
        }
    }

    private fun getAdapter(context: Context): BluetoothAdapter? {
        return try {
            val manager = context.applicationContext.getSystemService(Context.BLUETOOTH_SERVICE) as? BluetoothManager
            manager?.adapter
        } catch (_: Exception) {
            null
        }
    }

    fun isBluetoothEnabled(context: Context): Boolean {
        return try {
            getAdapter(context)?.isEnabled == true
        } catch (_: Exception) {
            false
        }
    }

    @SuppressLint("MissingPermission")
    fun listPairedDevices(context: Context): List<PairedBluetoothDevice> {
        if (!hasConnectPermission(context)) return emptyList()
        return try {
            val adapter = getAdapter(context) ?: return emptyList()
            if (!adapter.isEnabled) return emptyList()
            adapter.bondedDevices.orEmpty()
                .map { device ->
                    val name = runCatching { device.name }.getOrNull()
                        ?.takeIf { it.isNotBlank() }
                        ?: device.address
                    PairedBluetoothDevice(name = name, address = device.address)
                }
                .sortedBy { it.name.lowercase() }
        } catch (e: Exception) {
            Log.w(TAG, "Failed to list paired Bluetooth devices: ${e.message}")
            emptyList()
        }
    }

    @SuppressLint("MissingPermission")
    @Throws(IOException::class)
    fun connectRfcomm(context: Context, deviceAddress: String): BluetoothSocket {
        if (!hasConnectPermission(context)) {
            throw IOException("Bluetooth permission (BLUETOOTH_CONNECT) is required")
        }
        val trimmedAddress = deviceAddress.trim()
        if (trimmedAddress.isEmpty()) {
            throw IOException("No paired Bluetooth PC selected")
        }
        val adapter = getAdapter(context)
            ?: throw IOException("Bluetooth is not supported on this device")
        if (!adapter.isEnabled) {
            throw IOException("Bluetooth is turned off")
        }

        val device = try {
            adapter.getRemoteDevice(trimmedAddress)
        } catch (e: IllegalArgumentException) {
            throw IOException("Invalid Bluetooth address: $trimmedAddress", e)
        }

        // Cancel ongoing Bluetooth discovery before connecting to maximize RFCOMM reliability.
        if (hasScanPermission(context)) {
            runCatching { adapter.cancelDiscovery() }
        }

        val socket = try {
            device.createRfcommSocketToServiceRecord(SERVICE_UUID)
        } catch (e: Exception) {
            throw IOException("Failed to create RFCOMM socket: ${e.message}", e)
        }

        try {
            socket.connect()
            return socket
        } catch (e: Exception) {
            try {
                socket.close()
            } catch (_: Exception) {
            }
            throw IOException("Bluetooth RFCOMM connect failed: ${e.message}", e)
        }
    }
}

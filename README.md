# VoxRelay

> 低延迟全双工跨端音频桥接工具（Windows 桌面端 + Android 移动端）  
> Low-latency full-duplex audio bridge between Windows desktop and Android.
>
> **Repositories & Releases**: [GitHub (`acam-infra/voxrelay`)](https://github.com/acam-infra/voxrelay) · [CNB Mirror & Releases (`wyysac/voxrelay`)](https://cnb.cool/wyysac/voxrelay)

VoxRelay 让 Android 手机同时作为 Windows 电脑的**无线/USB 麦克风（上行）**与**无线/USB 扬声器（下行）**，采用纯 Go 事件驱动 WASAPI + VivaUI v0.7.0 桌面端与原生 Kotlin/Jetpack Compose 客户端，围绕 5 ms 非分片 UDP 帧、4+1 XOR FEC（20 ms 组跨度）、自适应抖动缓冲与 TCP 模式 FEC 自动旁路构建低抖动、低功耗实时音频通路。

## 架构概览 / Architecture Overview

```text
voxrelay/
├── desktop/                # Windows 桌面端（Go 1.26 + VivaUI v0.7.0 + CLI + 事件驱动纯 Go WASAPI）
│   ├── cmd/voxrelay/       # VivaUI 图形界面入口（voxrelay.exe）
│   ├── cmd/voxrelay-cli/   # 命令行/无头服务入口（voxrelay-cli.exe）
│   └── internal/           # protocol / transport / engine / audio（事件驱动 WASAPI Loopback & 虚拟麦写入）
├── android/                # Android 客户端（Kotlin + Jetpack Compose + 低延迟 AudioRecord/AudioTrack）
├── docs/PROTOCOL.md        # Wire Protocol v1 字节级协议规范
└── .github/workflows/ci.yml
```

- **Windows 桌面端 (`desktop/`)**：基于 **Go 1.26** 与 **VivaUI v0.7.0**（按需 D3D11 脏区失效渲染，空闲 0% GPU 占用）构建，提供 GUI（`voxrelay.exe`）与 CLI（`voxrelay-cli.exe`）双入口；使用纯 Go 事件驱动 WASAPI（支持设备周期轮询回退）采集系统播放音频并将手机上行语音写入虚拟麦克风，并配合空闲流门控在静音/关闭通道时停止采集与回放线程。
- **Android 客户端 (`android/`)**：基于 **Kotlin** 与 **Jetpack Compose**（独立 20 Hz 遥测 `StateFlow` 隔离高频电平更新，后台零仪表唤醒）构建，采用 `AudioRecord` / `AudioTrack`（`PERFORMANCE_MODE_LOW_LATENCY`、`MODE_IN_COMMUNICATION` + `TYPE_BUILTIN_SPEAKER` 系统级 AEC、按需作用域 `WifiLock`/`WakeLock` 与本地静音隐私门控）。

## 核心特性 / Key Features

- **全双工双向音频（Mobile Mic + Mobile Speaker）**：支持 48 kHz 单声道麦克风上行与 48 kHz 立体声系统音频下行，独立静音、增益与音量同步控制（由 Android 端作为单一 DSP 所有者执行增益与音量缩放，避免双端重复衰减）。
- **5 ms 非分片 UDP + 4+1 XOR FEC（20 ms 跨度）+ 自适应抖动缓冲**：单帧 5 ms `PCM16LE`（单声道 504 B / 立体声 984 B），避免 Ethernet/Wi-Fi IP 分片；UDP 模式下每 4 帧附带 1 帧 XOR 冗余包（20 ms 组跨度 / 25% 额外带宽），确保校验包在 `25 ms` 默认抖动缓冲截止前到达并恢复单包丢失，配合 `20–60 ms` 自适应抖动缓冲。
- **USB `adb reverse` 与 TCP 模式 FEC 旁路**：在 Wi-Fi 干扰严重或 UDP 受限环境下，可通过 `adb reverse tcp:19554 tcp:19554` 切换至单 TCP 多路复用传输（`VXRC` 控制帧 + `VXRA` 音频帧）；TCP 模式下自动旁路关闭 XOR FEC（TCP-mode FEC bypass）与抖动缓冲，获得极低抖动连接。
- **Go 1.26 + VivaUI v0.7.0 + 事件驱动 WASAPI**：桌面 GUI 采用 VivaUI v0.7.0 按需 D3D11 失效机制实现空闲 0% GPU 占用；免 CGo 纯 Go WASAPI 支持事件驱动回调（自动回退至设备周期轮询）与空闲流门控，原生适配 **Steam Streaming Microphone** 与 **VB-Cable** 作为上行虚拟输入设备。
- **低延迟低功耗 Android 音频引擎**：`AudioRecord` / `AudioTrack` 启用 `PERFORMANCE_MODE_LOW_LATENCY`，外放模式通过 `MODE_IN_COMMUNICATION` + `TYPE_BUILTIN_SPEAKER` 路由触发系统级硬件 AEC；按活动传输作用域管理 `WifiLock`/`WakeLock`，本地静音隐私门控（local mute privacy gate）在静音时直接截断上行音频，20 Hz 独立遥测 `StateFlow` 避免全屏重组且在后台零仪表唤醒。

## 快速开始 / Quick Start

### 1. Windows 桌面端（`winown`）

**前置条件**：
- Windows 10/11，已安装 Go 1.26+
- 已安装虚拟麦克风驱动（推荐 **Steam Streaming Microphone** 或 **VB-Cable**）
- 局域网 Wi-Fi 模式下放行防火墙端口：`TCP 19554`、`UDP 19555`、`UDP 19556`（局域网自动发现）

**构建与运行**：

```powershell
cd desktop
go mod tidy
go test -race -v ./internal/protocol/... ./internal/transport/... ./internal/audio/... ./internal/engine/...

# 构建 GUI 与 CLI 可执行文件
go build -o dist/voxrelay.exe ./cmd/voxrelay
go build -o dist/voxrelay-cli.exe ./cmd/voxrelay-cli

# 启动 VivaUI 桌面端（或使用 voxrelay-cli.exe）
.\dist\voxrelay.exe
```

### 2. Android 客户端（`Realme RMX5010`）

**前置条件**：
- JDK 21 + Gradle 8.11.1 + Android SDK（已配置 `ANDROID_HOME` 或 `android/local.properties`）
- 手机开启 USB 调试并通过 `adb devices` 确认连接

**构建与安装**：

```bash
cd android
gradle testDebugUnitTest assembleDebug
adb install -r app/build/outputs/apk/debug/app-debug.apk
```

**连接方式**：
- **Wi-Fi 局域网自动发现 / UDP 模式（默认）**：桌面端监听 `UDP 19556` 自动响应 `VOXRELAY_DISCOVER` 局域网探测（返回主机名、`tcp_port`、`udp_port` 与蓝牙可用状态）；也可手动填写桌面端 IP（端口 `19554`），保持 `UDP` 传输自动完成握手与 UDP 打洞。
- **Wi-Fi Direct 模式（`wifi_direct`）**：无路由器场景下点对点直连，沿用 `TCP 19554` 控制面 + `UDP 19555` 音频/4+1 XOR FEC 低延迟通路。
- **蓝牙 Classic RFCOMM 模式（`bluetooth`）**：Windows 桌面端通过纯 Go Win32 `ws2_32.dll`（`AF_BTH` / `BTHPROTO_RFCOMM`）发布 SDP 服务 `"VoxRelay Audio"`（UUID `7a520001-8c3e-4d9a-b1f2-6e4c8a9b0101`），与 TCP 模式共用可靠流多路复用且自动旁路 FEC；若主机无蓝牙适配器则自动降级不影响 TCP/UDP 启动。
- **USB 模式（`adb reverse`）**：在电脑端执行端口转发后，在 App 中连接 `127.0.0.1:19554` 并选择 `TCP` 模式（自动旁路 FEC）：

```powershell
adb reverse tcp:19554 tcp:19554
```

## 协议概要 / Protocol Summary

VoxRelay Wire Protocol v1 在桌面端与 Android 端保持逐字节一致，完整规范见 [`docs/PROTOCOL.md`](docs/PROTOCOL.md)：

| 通道 | 协议 / 默认端口 | 帧标识与用途 |
| :--- | :--- | :--- |
| 控制面（及 USB/TCP 音频） | `TCP 19554` | `VXRC`（JSON 控制信封：`hello` / `hello_ack` / `control` / `ping` / `pong` / `stats`）与可选 `VXRA` 复用（TCP 模式旁路 FEC） |
| 音频数据与 FEC | `UDP 19555` | `VXRA`（24 字节 Big-Endian 帧头 + `PCM16LE` 负载或 4+1 XOR FEC 校验块，20 ms 跨度；用于 `udp` / `wifi_direct`） |
| 局域网自动发现 | `UDP 19556` | `VOXRELAY_DISCOVER` 探测响应（JSON：`service` / `hostname` / `tcp_port` / `udp_port` / `bluetooth`） |
| 蓝牙可靠音频流 | Bluetooth RFCOMM (`7a520001-8c3e-4d9a-b1f2-6e4c8a9b0101`) | SDP `"VoxRelay Audio"`，`VXRC` + `VXRA` 可靠流复用（自动旁路 FEC，Windows 纯 Go `AF_BTH`） |

- **心跳与遥测**：服务端每 `500 ms` 发送 `ping` 计算 RTT（`4 s` 无 `pong` 自动断开，TCP 写入 `2 s` 超时），每 `1 s` 推送 `stats`（RTT、上下行丢包率、抖动与 RMS 电平）。
- **自适应抖动缓冲**：基于 RFC 3550 抖动估计动态收敛于 `20–60 ms`（初始 `25 ms`），与 4+1 XOR FEC 解码器联动补包，空闲时自动休眠零唤醒。

## 代码仓库与发布 / Repositories & Releases

- **GitHub**：<https://github.com/acam-infra/voxrelay>
- **CNB 镜像与构建发布**：<https://cnb.cool/wyysac/voxrelay>

## 许可证 / License

本项目基于 [Apache License 2.0](LICENSE) 开源。

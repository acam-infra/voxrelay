# VoxRelay

> 低延迟全双工跨端音频桥接工具（Windows 桌面端 + Android 移动端）  
> Low-latency full-duplex audio bridge between Windows desktop and Android (`acam-infra/voxrelay`).

VoxRelay 让 Android 手机同时作为 Windows 电脑的**无线/USB 麦克风（上行）**与**无线/USB 扬声器（下行）**，采用纯 Go WASAPI 桌面端与原生 Kotlin/Jetpack Compose 客户端，围绕 5 ms 非分片 UDP 帧与 12+1 XOR FEC 构建低抖动实时音频通路。

## 架构概览 / Architecture Overview

```text
voxrelay/
├── desktop/                # Windows 桌面端（Go 1.26 + VivaUI GUI + CLI + 纯 Go WASAPI）
│   ├── cmd/voxrelay/       # VivaUI 图形界面入口（voxrelay.exe）
│   ├── cmd/voxrelay-cli/   # 命令行/无头服务入口（voxrelay-cli.exe）
│   └── internal/           # protocol / transport / audio（WASAPI Loopback & 虚拟麦写入）
├── android/                # Android 客户端（Kotlin + Jetpack Compose + AudioRecord/AudioTrack）
├── docs/PROTOCOL.md        # Wire Protocol v1 字节级协议规范
└── .github/workflows/ci.yml
```

- **Windows 桌面端 (`desktop/`)**：基于 Go 1.26 与 VivaUI 构建，提供 GUI（`voxrelay.exe`）与 CLI（`voxrelay-cli.exe`）双入口；使用纯 Go WASAPI Loopback 采集系统播放音频，并将手机上行语音写入虚拟麦克风设备。
- **Android 客户端 (`android/`)**：基于 Kotlin 与 Jetpack Compose 构建，使用低延迟 `AudioRecord` / `AudioTrack` 同步实现麦克风采集与扬声器回放，并在外放模式下自动启用硬件 AEC。

## 核心特性 / Key Features

- **全双工双向音频（Mobile Mic + Mobile Speaker）**：支持 48 kHz 单声道麦克风上行与 48 kHz 立体声系统音频下行，独立静音、增益与音量同步控制。
- **5 ms 非分片 UDP + 12+1 XOR FEC**：单帧 5 ms `PCM16LE`（单声道 504 B / 立体声 984 B），避免 Ethernet/Wi-Fi IP 分片；每 12 帧附带 1 帧 XOR 冗余包（约 8.3% 额外带宽），无需重传即可恢复单包丢失，配合 20–60 ms 自适应抖动缓冲。
- **USB `adb reverse` 模式**：在 Wi-Fi 干扰严重或 UDP 受限环境下，可通过 `adb reverse tcp:19554 tcp:19554` 切换至单 TCP 多路复用传输（`VXRC` 控制帧 + `VXRA` 音频帧），获得极低抖动连接。
- **纯 Go WASAPI Loopback + 虚拟麦克风支持**：免 CGo 依赖采集 Windows 桌面音频，原生适配 **Steam Streaming Microphone** 与 **VB-Cable** 作为上行虚拟输入设备。
- **外放自动硬件 AEC**：Android 端切换至扬声器外放时自动启用设备硬件回声消除（Acoustic Echo Cancellation），降低全双工通话回声。

## 快速开始 / Quick Start

### 1. Windows 桌面端（`winown`）

**前置条件**：
- Windows 10/11，已安装 Go 1.26+
- 已安装虚拟麦克风驱动（推荐 **Steam Streaming Microphone** 或 **VB-Cable**）
- 局域网 Wi-Fi 模式下放行防火墙端口：`TCP 19554`、`UDP 19555`

**构建与运行**：

```powershell
cd desktop
go mod tidy
go test -v ./internal/protocol/... ./internal/transport/... ./internal/audio/...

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
- **Wi-Fi UDP 模式（默认）**：在 App 中填写桌面端局域网 IP（端口 `19554`），保持 `UDP` 传输即可自动完成握手与 UDP 打洞。
- **USB 模式（`adb reverse`）**：在电脑端执行端口转发后，在 App 中连接 `127.0.0.1:19554` 并选择 `TCP` 模式：

```powershell
adb reverse tcp:19554 tcp:19554
```

## 协议概要 / Protocol Summary

VoxRelay Wire Protocol v1 在桌面端与 Android 端保持逐字节一致，完整规范见 [`docs/PROTOCOL.md`](docs/PROTOCOL.md)：

| 通道 | 协议 / 默认端口 | 帧标识与用途 |
| :--- | :--- | :--- |
| 控制面（及 USB/TCP 音频） | `TCP 19554` | `VXRC`（JSON 控制信封：`hello` / `hello_ack` / `control` / `ping` / `pong` / `stats`）与可选 `VXRA` 复用 |
| 音频数据与 FEC | `UDP 19555` | `VXRA`（24 字节 Big-Endian 帧头 + `PCM16LE` 负载或 12+1 XOR FEC 校验块） |

- **心跳与遥测**：服务端每 `500 ms` 发送 `ping` 计算 RTT，每 `1 s` 推送 `stats`（RTT、上下行丢包率、抖动与 RMS 电平）。
- **自适应抖动缓冲**：基于 RFC 3550 抖动估计动态收敛于 `20–60 ms`（初始 `25 ms`），并与 FEC 解码器联动补包。

## 许可证 / License

本项目基于 [Apache License 2.0](LICENSE) 开源。

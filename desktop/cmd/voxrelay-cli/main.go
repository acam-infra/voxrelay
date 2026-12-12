package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/acam-infra/voxrelay/desktop/internal/audio"
	"github.com/acam-infra/voxrelay/desktop/internal/engine"
	"github.com/acam-infra/voxrelay/desktop/internal/protocol"
)

func main() {
	port := flag.Int("port", protocol.DefaultTCPPort, "TCP control/audio listen port")
	udpPort := flag.Int("udp", protocol.DefaultUDPPort, "UDP audio listen port")
	usb := flag.Bool("usb", false, "Automatically configure adb reverse USB tunnel")
	listDevices := flag.Bool("list-devices", false, "List active audio render endpoints and exit")
	virtualMic := flag.String("virtual-mic", "", "Virtual microphone render endpoint name or ID substring")
	loopback := flag.String("loopback", "", "Loopback render endpoint name or ID substring (empty = system default)")
	micGain := flag.Float64("mic-gain", 0.0, "Initial microphone gain in dB (-12 to +18)")
	noMic := flag.Bool("no-mic", false, "Disable mobile mic -> PC virtual mic path")
	noSpeaker := flag.Bool("no-speaker", false, "Disable PC speaker -> mobile speaker path")
	flag.Parse()

	eng := audio.NewEngine()
	defer eng.Close()

	if *listDevices {
		devs, err := eng.ListRenderDevices()
		if err != nil {
			log.Fatalf("Failed to list render devices: %v", err)
		}
		if len(devs) == 0 {
			fmt.Println("No active render devices found.")
			return
		}
		fmt.Printf("Found %d active render device(s):\n", len(devs))
		for i, d := range devs {
			var tags []string
			if d.IsDefault {
				tags = append(tags, "DEFAULT")
			}
			if d.IsVirtualMic {
				tags = append(tags, "VIRTUAL_MIC")
			}
			tagStr := ""
			if len(tags) > 0 {
				tagStr = " [" + strings.Join(tags, ", ") + "]"
			}
			fmt.Printf("  %d. %s%s\n     ID: %s\n", i+1, d.Name, tagStr, d.ID)
		}
		return
	}

	cfg := engine.DefaultConfig()
	cfg.TCPPort = *port
	cfg.UDPPort = *udpPort
	cfg.VirtualMicDeviceID = *virtualMic
	cfg.LoopbackDeviceID = *loopback
	cfg.MicGainDB = *micGain
	cfg.MicEnabled = !*noMic
	cfg.SpeakerEnabled = !*noSpeaker

	ctrl := engine.NewController(cfg, eng)
	defer ctrl.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *usb {
		serial, err := ctrl.SetupUSBTunnel(ctx)
		if err != nil {
			log.Printf("Warning: USB ADB tunnel setup failed: %v", err)
		} else {
			log.Printf("USB ADB reverse tunnel active on device %s (tcp:%d -> tcp:%d)", serial, cfg.TCPPort, cfg.TCPPort)
		}
	}

	var lastConnected bool
	var lastDevice string
	ctrl.SetOnStateChange(func(s engine.Snapshot) {
		if s.Connected != lastConnected || s.DeviceName != lastDevice {
			lastConnected = s.Connected
			lastDevice = s.DeviceName
			if s.Connected {
				log.Printf("Client connected: %s (%s, %s)", s.DeviceName, s.TransportMode, s.RemoteAddr)
			} else {
				log.Printf("Client disconnected")
			}
		}
	})

	if err := ctrl.Start(ctx); err != nil {
		log.Fatalf("Failed to start VoxRelay server: %v", err)
	}

	snap := ctrl.Snapshot()
	log.Printf("VoxRelay headless server listening on TCP %s / UDP %s (UDP 19556 auto-discovery active)", snap.TCPAddr, snap.UDPAddr)
	if len(snap.LocalIPs) > 0 {
		log.Printf("Wi-Fi LAN IPs:            %s", strings.Join(snap.LocalIPs, ", "))
	} else {
		log.Printf("Wi-Fi LAN IPs:            None detected")
	}
	if len(snap.WiFiDirectIPs) > 0 {
		log.Printf("Wi-Fi Direct/Hotspot IPs: %s", strings.Join(snap.WiFiDirectIPs, ", "))
	} else {
		log.Printf("Wi-Fi Direct/Hotspot IPs: Not detected")
	}
	btStatus := "Unavailable"
	if snap.BluetoothReady {
		btStatus = "Listening"
	}
	log.Printf("Bluetooth RFCOMM:         %s", btStatus)
	log.Printf("Loopback device:          %s", valueOr(snap.LoopbackDeviceName, "System Default"))
	log.Printf("Virtual Mic output:       %s", valueOr(snap.VirtualMicDeviceName, "None"))
	if snap.LastError != "" {
		log.Printf("Audio notice: %s", snap.LastError)
	}

	statsTicker := time.NewTicker(5 * time.Second)
	defer statsTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Printf("Shutting down VoxRelay...")
			return
		case <-statsTicker.C:
			s := ctrl.Snapshot()
			if s.Connected {
				log.Printf(
					"Stats [%s %s]: RTT=%.1fms Loss(UL/DL)=%.1f%%/%.1f%% Jitter=%.1fms RMS(UL/DL)=%.2f/%.2f",
					s.DeviceName,
					strings.ToUpper(s.TransportMode),
					s.RTTMS,
					s.UplinkLossPct,
					s.DownlinkLossPct,
					s.JitterMS,
					s.UplinkRMS,
					s.DownlinkRMS,
				)
			}
		}
	}
}

func valueOr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

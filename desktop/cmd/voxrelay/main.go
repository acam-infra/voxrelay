package main

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/acam-infra/voxrelay/desktop/internal/audio"
	"github.com/acam-infra/voxrelay/desktop/internal/engine"
	"github.com/vivaui/viva/app"
	"github.com/vivaui/viva/gfx"
	"github.com/vivaui/viva/ui"
	"github.com/vivaui/viva/ui/desktop"
)

type model struct {
	ctrl     *engine.Controller
	delivery *app.Delivery
	snap     engine.Snapshot

	micEnabled     bool
	speakerEnabled bool
	micMuted       bool
	speakerMuted   bool
	keepAwake      bool
	sleepRelease   func()
	sleepStatus    string
}

func newModel(ctrl *engine.Controller, delivery *app.Delivery) *model {
	snap := ctrl.Snapshot()
	return &model{
		ctrl:           ctrl,
		delivery:       delivery,
		snap:           snap,
		micEnabled:     snap.MicEnabled,
		speakerEnabled: snap.SpeakerEnabled,
		micMuted:       snap.MicMuted,
		speakerMuted:   snap.SpeakerMuted,
	}
}

func (m *model) applySnapshot(s engine.Snapshot) {
	m.snap = s
	m.micEnabled = s.MicEnabled
	m.speakerEnabled = s.SpeakerEnabled
	m.micMuted = s.MicMuted
	m.speakerMuted = s.SpeakerMuted
}

func (m *model) toggleKeepAwake(enable bool) {
	if enable {
		if m.sleepRelease == nil {
			rel, err := app.PreventSleep("VoxRelay audio streaming")
			if err != nil {
				m.keepAwake = false
				m.sleepStatus = fmt.Sprintf("Keep Awake unavailable: %v", err)
				return
			}
			m.sleepRelease = rel
			m.sleepStatus = "System sleep prevented while running"
		}
		return
	}
	if m.sleepRelease != nil {
		m.sleepRelease()
		m.sleepRelease = nil
	}
	m.sleepStatus = ""
}

func (m *model) cleanup() {
	if m.sleepRelease != nil {
		m.sleepRelease()
		m.sleepRelease = nil
	}
	_ = m.ctrl.Close()
}

func (m *model) page() {
	ui.Column().Fill().Pad(24).Gap(12).Children(func() {
		// Title & Status
		ui.Text("VoxRelay").FontSize(20).Bold()
		ui.Text(m.statusLine())
		ui.Text(m.networkLine())
		ui.Text(fmt.Sprintf("USB ADB: %s", m.snap.USBStatus))

		// Primary action buttons
		ui.Row().Gap(8).Children(func() {
			if m.snap.Running {
				if ui.Button("Stop Server").Clicked() {
					go func() {
						_ = m.ctrl.Stop()
					}()
				}
			} else {
				if ui.Button("Start Server").Clicked() {
					go func() {
						_ = m.ctrl.Start(context.Background())
					}()
				}
			}

			if ui.Button("Setup USB ADB Tunnel").Clicked() {
				go func() {
					_, _ = m.ctrl.SetupUSBTunnel(context.Background())
				}()
			}

			if ui.Button("Refresh Devices").Clicked() {
				go func() {
					_, _ = m.ctrl.RefreshDevices()
				}()
			}
		})

		// Audio Routing & Power Switches
		ui.Text("Audio Routing & Controls").FontSize(14).Bold()

		prevMic := m.micEnabled
		ui.Switch(&m.micEnabled, "Mobile Mic -> PC Virtual Mic")
		if m.micEnabled != prevMic {
			val := m.micEnabled
			go m.ctrl.SetMicEnabled(val)
		}

		prevSpk := m.speakerEnabled
		ui.Switch(&m.speakerEnabled, "PC Speaker -> Mobile Speaker")
		if m.speakerEnabled != prevSpk {
			val := m.speakerEnabled
			go m.ctrl.SetSpeakerEnabled(val)
		}

		prevMicMute := m.micMuted
		ui.Switch(&m.micMuted, "Mute Mic")
		if m.micMuted != prevMicMute {
			val := m.micMuted
			go m.ctrl.SetMicMuted(val)
		}

		prevSpkMute := m.speakerMuted
		ui.Switch(&m.speakerMuted, "Mute Speaker")
		if m.speakerMuted != prevSpkMute {
			val := m.speakerMuted
			go m.ctrl.SetSpeakerMuted(val)
		}

		prevAwake := m.keepAwake
		ui.Switch(&m.keepAwake, "Keep Awake")
		if m.keepAwake != prevAwake {
			m.toggleKeepAwake(m.keepAwake)
		}
		if m.sleepStatus != "" {
			ui.Text(m.sleepStatus)
		}

		// Mic Gain Controls
		ui.Row().Gap(8).Children(func() {
			ui.Text(fmt.Sprintf("Mic Gain: %+.1f dB", m.snap.MicGainDB))
			if ui.Button("-3 dB").Clicked() {
				next := m.snap.MicGainDB - 3.0
				go m.ctrl.SetMicGainDB(next)
			}
			if ui.Button("0 dB").Clicked() {
				go m.ctrl.SetMicGainDB(0.0)
			}
			if ui.Button("+3 dB").Clicked() {
				next := m.snap.MicGainDB + 3.0
				go m.ctrl.SetMicGainDB(next)
			}
		})

		// WASAPI Device Selection
		ui.Text("Windows Audio Devices").FontSize(14).Bold()
		loopName := m.snap.LoopbackDeviceName
		if loopName == "" {
			loopName = "System Default"
		}
		ui.Row().Gap(8).Children(func() {
			ui.Text(fmt.Sprintf("Loopback Source: %s", loopName))
			if ui.Button("Next Loopback").Clicked() {
				go func() {
					_ = m.ctrl.CycleLoopbackDevice()
				}()
			}
		})

		virtName := m.snap.VirtualMicDeviceName
		if virtName == "" {
			virtName = "None detected (install Steam Mic / VB-CABLE)"
		}
		ui.Row().Gap(8).Children(func() {
			ui.Text(fmt.Sprintf("Virtual Mic Output: %s", virtName))
			if ui.Button("Next Virtual Mic").Clicked() {
				go func() {
					_ = m.ctrl.CycleVirtualMicDevice()
				}()
			}
		})

		// Live Audio Levels & Link Telemetry
		ui.Text("Live Telemetry").FontSize(14).Bold()
		ui.Text(fmt.Sprintf("Uplink Mic   %s", formatRMSBar(m.snap.UplinkRMS)))
		ui.Text(fmt.Sprintf("Downlink Spk %s", formatRMSBar(m.snap.DownlinkRMS)))
		ui.Text(fmt.Sprintf(
			"RTT: %.1f ms | Loss UL/DL: %.1f%% / %.1f%% | Jitter: %.1f ms",
			m.snap.RTTMS,
			m.snap.UplinkLossPct,
			m.snap.DownlinkLossPct,
			m.snap.JitterMS,
		))

		if m.snap.LastError != "" {
			ui.Text(fmt.Sprintf("Notice: %s", m.snap.LastError))
		}
	})
}

func (m *model) statusLine() string {
	if !m.snap.Running {
		return "Status: Stopped"
	}
	if !m.snap.Connected {
		return "Status: Listening (waiting for Android client...)"
	}
	name := m.snap.DeviceName
	if name == "" {
		name = m.snap.RemoteAddr
	}
	return fmt.Sprintf("Status: Connected to %s (%s)", name, strings.ToUpper(m.snap.TransportMode))
}

func (m *model) networkLine() string {
	ipStr := "127.0.0.1"
	if len(m.snap.LocalIPs) > 0 {
		ipStr = strings.Join(m.snap.LocalIPs, ", ")
	}
	return fmt.Sprintf("LAN: %s | TCP :%d / UDP :%d", ipStr, m.snap.TCPPort, m.snap.UDPPort)
}

func formatRMSBar(rms float64) string {
	if rms < 0 {
		rms = 0
	}
	if rms > 1 {
		rms = 1
	}
	const width = 20
	filled := int(math.Round(rms * width))
	if filled > width {
		filled = width
	}
	bar := strings.Repeat("#", filled) + strings.Repeat(".", width-filled)
	pct := int(math.Round(rms * 100.0))
	dbStr := "-inf dB"
	if rms > 1e-5 {
		dbStr = fmt.Sprintf("%+.1f dB", 20.0*math.Log10(rms))
	}
	return fmt.Sprintf("[%s] %3d%% (%s)", bar, pct, dbStr)
}

func main() {
	eng := audio.NewEngine()
	ctrl := engine.NewController(engine.DefaultConfig(), eng)

	var delivery app.Delivery
	var canvas gfx.Canvas
	theme := gfx.LightTheme()

	m := newModel(ctrl, &delivery)
	defer m.cleanup()

	ctrl.SetOnStateChange(func(snap engine.Snapshot) {
		m.delivery.Post(func() {
			m.applySnapshot(snap)
		})
	})

	page := ui.NewPage(ui.PageConfig{
		View:  m.page,
		Theme: &theme,
	})
	cfg := desktop.Configure(page, app.Config{
		Title:    "VoxRelay",
		Width:    560,
		Height:   620,
		Delivery: &delivery,
	})
	app.RunCanvas(cfg, &canvas)
}

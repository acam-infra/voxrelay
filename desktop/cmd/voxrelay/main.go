package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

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
	inv      *app.Invalidator
	snap     engine.Snapshot

	micEnabled     bool
	speakerEnabled bool
	micMuted       bool
	speakerMuted   bool
	keepAwake      bool
	sleepRelease   func()
	sleepStatus    string

	// Monotonic revisions prevent stale 100 ms telemetry snapshots from snapping
	// toggles back while an async controller update is still in flight.
	micEnabledRev     uint64
	micEnabledPending bool
	spkEnabledRev     uint64
	spkEnabledPending bool
	micMutedRev       uint64
	micMutedPending   bool
	spkMutedRev       uint64
	spkMutedPending   bool

	// Per-action busy flags prevent overlapping clicks from racing.
	serverBusy   bool
	usbBusy      bool
	refreshBusy  bool
	loopbackBusy bool
	virtMicBusy  bool
}

func newModel(ctrl *engine.Controller, delivery *app.Delivery, inv *app.Invalidator) *model {
	snap := ctrl.Snapshot()
	return &model{
		ctrl:           ctrl,
		delivery:       delivery,
		inv:            inv,
		snap:           snap,
		micEnabled:     snap.MicEnabled,
		speakerEnabled: snap.SpeakerEnabled,
		micMuted:       snap.MicMuted,
		speakerMuted:   snap.SpeakerMuted,
	}
}

func (m *model) applySnapshot(s engine.Snapshot) {
	changed := visibleStateChanged(m.snap, s)
	m.snap = s

	if !m.micEnabledPending {
		if m.micEnabled != s.MicEnabled {
			m.micEnabled = s.MicEnabled
			changed = true
		}
	}
	if !m.spkEnabledPending {
		if m.speakerEnabled != s.SpeakerEnabled {
			m.speakerEnabled = s.SpeakerEnabled
			changed = true
		}
	}
	if !m.micMutedPending {
		if m.micMuted != s.MicMuted {
			m.micMuted = s.MicMuted
			changed = true
		}
	}
	if !m.spkMutedPending {
		if m.speakerMuted != s.SpeakerMuted {
			m.speakerMuted = s.SpeakerMuted
			changed = true
		}
	}

	if changed && m.inv != nil {
		m.inv.Invalidate()
	}
}

func visibleStateChanged(a, b engine.Snapshot) bool {
	if a.Running != b.Running ||
		a.Connected != b.Connected ||
		a.SessionID != b.SessionID ||
		a.TCPPort != b.TCPPort ||
		a.UDPPort != b.UDPPort ||
		a.DeviceName != b.DeviceName ||
		a.TransportMode != b.TransportMode ||
		a.RemoteAddr != b.RemoteAddr ||
		a.BluetoothReady != b.BluetoothReady ||
		a.USBConnected != b.USBConnected ||
		a.USBStatus != b.USBStatus ||
		a.LoopbackDeviceName != b.LoopbackDeviceName ||
		a.VirtualMicDeviceName != b.VirtualMicDeviceName ||
		a.MicEnabled != b.MicEnabled ||
		a.SpeakerEnabled != b.SpeakerEnabled ||
		a.MicMuted != b.MicMuted ||
		a.SpeakerMuted != b.SpeakerMuted ||
		a.LastError != b.LastError {
		return true
	}
	if !slices.Equal(a.LocalIPs, b.LocalIPs) || !slices.Equal(a.WiFiDirectIPs, b.WiFiDirectIPs) {
		return true
	}
	if math.Round(a.MicGainDB*10) != math.Round(b.MicGainDB*10) ||
		math.Round(a.SpeakerVolume*100) != math.Round(b.SpeakerVolume*100) {
		return true
	}
	if quantizeRMS(a.UplinkRMS) != quantizeRMS(b.UplinkRMS) ||
		quantizeRMS(a.DownlinkRMS) != quantizeRMS(b.DownlinkRMS) {
		return true
	}
	if math.Round(a.RTTMS*10) != math.Round(b.RTTMS*10) ||
		math.Round(a.UplinkLossPct*10) != math.Round(b.UplinkLossPct*10) ||
		math.Round(a.DownlinkLossPct*10) != math.Round(b.DownlinkLossPct*10) ||
		math.Round(a.JitterMS*10) != math.Round(b.JitterMS*10) {
		return true
	}
	return false
}

func quantizeRMS(rms float64) int {
	return int(math.Round(clampUnit(rms) * 200.0))
}

func clampUnit(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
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

func (m *model) runAction(busy *bool, fn func()) {
	if *busy {
		return
	}
	*busy = true
	go func() {
		fn()
		m.delivery.Post(func() {
			*busy = false
			m.applySnapshot(m.ctrl.Snapshot())
			if m.inv != nil {
				m.inv.Invalidate()
			}
		})
	}()
}

func (m *model) page() {
	ui.Scroll().Fill().Children(func() {
		ui.Column().FillWidth().Pad(20).Gap(12).Children(func() {
			// Title & Connection Status
			ui.Text("VoxRelay").FontSize(20).Bold()
			ui.Text(m.statusLine())
			ui.Text("Connection Modes").FontSize(14).Bold()
			ui.Text(m.lanLine())
			ui.Text(m.wifiDirectLine())
			ui.Text(m.bluetoothLine())
			ui.Text(fmt.Sprintf("USB ADB: %s", m.snap.USBStatus))

			// Primary action buttons
			ui.Row().Gap(8).Children(func() {
				if m.snap.Running {
					if ui.Button("Stop Server").Disabled(m.serverBusy).Clicked() {
						m.runAction(&m.serverBusy, func() {
							_ = m.ctrl.Stop()
						})
					}
				} else {
					if ui.Button("Start Server").Disabled(m.serverBusy).Clicked() {
						m.runAction(&m.serverBusy, func() {
							_ = m.ctrl.Start(context.Background())
						})
					}
				}

				if m.snap.USBConnected {
					if ui.Button("Teardown USB Tunnel").Disabled(m.usbBusy).Clicked() {
						m.runAction(&m.usbBusy, func() {
							_ = m.ctrl.TeardownUSBTunnel()
						})
					}
				} else {
					if ui.Button("Setup USB ADB Tunnel").Disabled(m.usbBusy).Clicked() {
						m.runAction(&m.usbBusy, func() {
							_, _ = m.ctrl.SetupUSBTunnel(context.Background())
						})
					}
				}

				if ui.Button("Refresh Devices").Disabled(m.refreshBusy).Clicked() {
					m.runAction(&m.refreshBusy, func() {
						_, _ = m.ctrl.RefreshDevices()
					})
				}
			})

			// Audio Routing & Power Switches
			ui.Text("Audio Routing & Controls").FontSize(14).Bold()

			prevMic := m.micEnabled
			ui.Switch(&m.micEnabled, "Mobile Mic -> PC Virtual Mic")
			if m.micEnabled != prevMic {
				val := m.micEnabled
				m.micEnabledRev++
				rev := m.micEnabledRev
				m.micEnabledPending = true
				go func() {
					m.ctrl.SetMicEnabled(val)
					m.delivery.Post(func() {
						if m.micEnabledRev == rev {
							m.micEnabledPending = false
							m.applySnapshot(m.ctrl.Snapshot())
						}
					})
				}()
			}

			prevSpk := m.speakerEnabled
			ui.Switch(&m.speakerEnabled, "PC Speaker -> Mobile Speaker")
			if m.speakerEnabled != prevSpk {
				val := m.speakerEnabled
				m.spkEnabledRev++
				rev := m.spkEnabledRev
				m.spkEnabledPending = true
				go func() {
					m.ctrl.SetSpeakerEnabled(val)
					m.delivery.Post(func() {
						if m.spkEnabledRev == rev {
							m.spkEnabledPending = false
							m.applySnapshot(m.ctrl.Snapshot())
						}
					})
				}()
			}

			prevMicMute := m.micMuted
			ui.Switch(&m.micMuted, "Mute Mic")
			if m.micMuted != prevMicMute {
				val := m.micMuted
				m.micMutedRev++
				rev := m.micMutedRev
				m.micMutedPending = true
				go func() {
					m.ctrl.SetMicMuted(val)
					m.delivery.Post(func() {
						if m.micMutedRev == rev {
							m.micMutedPending = false
							m.applySnapshot(m.ctrl.Snapshot())
						}
					})
				}()
			}

			prevSpkMute := m.speakerMuted
			ui.Switch(&m.speakerMuted, "Mute Speaker")
			if m.speakerMuted != prevSpkMute {
				val := m.speakerMuted
				m.spkMutedRev++
				rev := m.spkMutedRev
				m.spkMutedPending = true
				go func() {
					m.ctrl.SetSpeakerMuted(val)
					m.delivery.Post(func() {
						if m.spkMutedRev == rev {
							m.spkMutedPending = false
							m.applySnapshot(m.ctrl.Snapshot())
						}
					})
				}()
			}

			prevAwake := m.keepAwake
			ui.Switch(&m.keepAwake, "Keep Awake")
			if m.keepAwake != prevAwake {
				m.toggleKeepAwake(m.keepAwake)
			}
			if m.sleepStatus != "" {
				ui.Text(m.sleepStatus)
			}

			// Mic Gain Controls (-12 to +18 dB)
			ui.Row().Gap(8).Items(ui.Center).Children(func() {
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

			// Speaker Volume Controls (0% to 150%)
			ui.Row().Gap(8).Items(ui.Center).Children(func() {
				ui.Text(fmt.Sprintf("Speaker Volume: %.0f%%", m.snap.SpeakerVolume*100.0))
				if ui.Button("-10%").Clicked() {
					next := math.Round((m.snap.SpeakerVolume-0.1)*100.0) / 100.0
					go m.ctrl.SetSpeakerVolume(next)
				}
				if ui.Button("100%").Clicked() {
					go m.ctrl.SetSpeakerVolume(1.0)
				}
				if ui.Button("+10%").Clicked() {
					next := math.Round((m.snap.SpeakerVolume+0.1)*100.0) / 100.0
					go m.ctrl.SetSpeakerVolume(next)
				}
			})

			// WASAPI Device Selection
			ui.Text("Windows Audio Devices").FontSize(14).Bold()
			loopName := m.snap.LoopbackDeviceName
			if loopName == "" {
				loopName = "System Default"
			}
			ui.Row().Gap(8).Items(ui.Center).Children(func() {
				ui.Text(fmt.Sprintf("Loopback Source: %s", loopName))
				if ui.Button("Next Loopback").Disabled(m.loopbackBusy).Clicked() {
					m.runAction(&m.loopbackBusy, func() {
						_ = m.ctrl.CycleLoopbackDevice()
					})
				}
			})

			virtName := m.snap.VirtualMicDeviceName
			if virtName == "" {
				virtName = "None detected (install Steam Mic / VB-CABLE)"
			}
			ui.Row().Gap(8).Items(ui.Center).Children(func() {
				ui.Text(fmt.Sprintf("Virtual Mic Output: %s", virtName))
				if ui.Button("Next Virtual Mic").Disabled(m.virtMicBusy).Clicked() {
					m.runAction(&m.virtMicBusy, func() {
						_ = m.ctrl.CycleVirtualMicDevice()
					})
				}
			})

			// Live Audio Levels & Link Telemetry
			ui.Text("Live Telemetry").FontSize(14).Bold()

			ulRMS := clampUnit(m.snap.UplinkRMS)
			ui.Column().FillWidth().Gap(4).Children(func() {
				ui.Text(fmt.Sprintf("Uplink Mic: %s", formatRMSValue(ulRMS)))
				ui.Progress(float32(ulRMS)).FillWidth().Height(8)
			})

			dlRMS := clampUnit(m.snap.DownlinkRMS)
			ui.Column().FillWidth().Gap(4).Children(func() {
				ui.Text(fmt.Sprintf("Downlink Spk: %s", formatRMSValue(dlRMS)))
				ui.Progress(float32(dlRMS)).FillWidth().Height(8)
			})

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

func (m *model) lanLine() string {
	addrs := []string{fmt.Sprintf("127.0.0.1:%d", m.snap.TCPPort)}
	if len(m.snap.LocalIPs) > 0 {
		addrs = make([]string, len(m.snap.LocalIPs))
		for i, ip := range m.snap.LocalIPs {
			addrs[i] = fmt.Sprintf("%s:%d", ip, m.snap.TCPPort)
		}
	}
	disc := "UDP 19556 auto-discovery standby"
	if m.snap.Running {
		disc = "UDP 19556 auto-discovery active"
	}
	return fmt.Sprintf("Wi-Fi LAN: %s (%s)", strings.Join(addrs, ", "), disc)
}

func (m *model) wifiDirectLine() string {
	if len(m.snap.WiFiDirectIPs) > 0 {
		addrs := make([]string, len(m.snap.WiFiDirectIPs))
		for i, ip := range m.snap.WiFiDirectIPs {
			addrs[i] = fmt.Sprintf("%s:%d", ip, m.snap.TCPPort)
		}
		return fmt.Sprintf("Wi-Fi Direct / Hotspot: %s", strings.Join(addrs, ", "))
	}
	return "Wi-Fi Direct / Hotspot: Not detected (enable Windows Mobile Hotspot / P2P)"
}

func (m *model) bluetoothLine() string {
	if !m.snap.Running {
		return "Bluetooth RFCOMM: Stopped"
	}
	if m.snap.BluetoothReady {
		return "Bluetooth: Listening (RFCOMM)"
	}
	return "Bluetooth: Unavailable (RFCOMM)"
}

func formatRMSValue(rms float64) string {
	pct := int(math.Round(rms * 100.0))
	dbStr := "-inf dB"
	if rms > 1e-5 {
		dbStr = fmt.Sprintf("%+.1f dB", 20.0*math.Log10(rms))
	}
	return fmt.Sprintf("%3d%% (%s)", pct, dbStr)
}

func logFatalError(err error) {
	msg := fmt.Sprintf("[%s] voxrelay: RunCanvas failed: %v\n", time.Now().Format(time.RFC3339), err)
	_, _ = os.Stderr.WriteString(msg)
	logPath := filepath.Join(os.TempDir(), "voxrelay.log")
	if f, openErr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); openErr == nil {
		_, _ = f.WriteString(msg)
		_ = f.Close()
	}
}

func main() {
	eng := audio.NewEngine()
	ctrl := engine.NewController(engine.DefaultConfig(), eng)

	inv := new(app.Invalidator)
	var delivery app.Delivery
	snapSlot := delivery.NewLatest()
	var canvas gfx.Canvas

	m := newModel(ctrl, &delivery, inv)
	defer m.cleanup()

	ctrl.SetOnStateChange(func(snap engine.Snapshot) {
		delivery.PostLatest(snapSlot, func() {
			m.applySnapshot(snap)
		})
	})

	page := ui.NewPage(ui.PageConfig{
		View:              m.page,
		FollowSystemTheme: true,
		Invalidator:       inv,
	})
	cfg := desktop.Configure(page, app.Config{
		Title:       "VoxRelay",
		Width:       580,
		Height:      740,
		MinWidth:    520,
		MinHeight:   540,
		Invalidator: inv,
		Delivery:    &delivery,
	})
	if err := app.RunCanvas(cfg, &canvas); err != nil {
		logFatalError(err)
		os.Exit(1)
	}
}

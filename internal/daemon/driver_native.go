//go:build !windows

package daemon

import (
	"log/slog"
	"strings"

	audiodriver "github.com/teatak/pudding-core/internal/audio/driver"
	portaudiodriver "github.com/teatak/pudding-core/internal/audio/driver/portaudio"
	aecproc "github.com/teatak/pudding-core/internal/audio/dsp/aec"
	nsproc "github.com/teatak/pudding-core/internal/audio/dsp/ns"
	"github.com/teatak/pudding-core/internal/audio/frame"
	"github.com/teatak/pudding-core/internal/config"
)

func defaultCaptureDriver(cfg config.AudioConfig) audiodriver.Driver {
	cfg = cfg.WithDefaults()
	if strings.ToLower(strings.TrimSpace(cfg.Driver.Type)) != "portaudio" {
		slog.Warn("daemon: unsupported audio driver", "driver", cfg.Driver.Type)
		return nil
	}
	return portaudiodriver.New(portaudiodriver.Config{
		InputFormat:  frame.Format{SampleRate: cfg.Driver.CaptureSampleRate, Channels: cfg.Driver.Channels},
		OutputFormat: frame.Format{SampleRate: cfg.Driver.PlaybackSampleRate, Channels: cfg.Driver.Channels},
		FrameMillis:  cfg.Driver.PeriodMillis,
	})
}

func defaultAEC(cfg config.AudioConfig, drv audiodriver.Driver) aecproc.Processor {
	cfg = cfg.WithDefaults()
	if !cfg.AECEnabled() {
		return nil
	}
	if drv == nil {
		return nil
	}
	if strings.ToLower(strings.TrimSpace(cfg.AEC.Model)) != "webrtc" {
		slog.Warn("daemon: unsupported aec model", "model", cfg.AEC.Model)
		return nil
	}
	format := drv.InputFormat()
	client, err := aecproc.NewWebRTCAEC(aecproc.WebRTCAECConfig{
		SampleRate:   format.SampleRate,
		Channels:     format.Channels,
		PeriodMillis: cfg.Driver.PeriodMillis,
	})
	if err != nil {
		slog.Warn("daemon: WebRTC AEC unavailable", "err", err)
		return nil
	}
	slog.Info("daemon: WebRTC AEC configured", "name", client.Name(), "sampleRate", format.SampleRate, "channels", format.Channels)
	return client
}

func defaultNS(cfg config.AudioConfig, drv audiodriver.Driver) nsproc.Processor {
	cfg = cfg.WithDefaults()
	if !cfg.NSEnabled() {
		return nil
	}
	if drv == nil {
		return nil
	}
	if strings.ToLower(strings.TrimSpace(cfg.NS.Model)) != "webrtc" {
		slog.Warn("daemon: unsupported ns model", "model", cfg.NS.Model)
		return nil
	}
	format := drv.InputFormat()
	client, err := nsproc.NewWebRTCNS(nsproc.WebRTCNSConfig{
		SampleRate:   format.SampleRate,
		Channels:     format.Channels,
		PeriodMillis: cfg.Driver.PeriodMillis,
		Level:        cfg.NS.Level,
	})
	if err != nil {
		slog.Warn("daemon: WebRTC NS unavailable", "err", err)
		return nil
	}
	slog.Info("daemon: WebRTC NS configured", "name", client.Name(), "level", client.Level(), "sampleRate", format.SampleRate, "channels", format.Channels)
	return client
}

package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	audioasr "github.com/teatak/pudding-core/internal/audio/asr"
	sherpaasr "github.com/teatak/pudding-core/internal/audio/asr/sherpa"
	"github.com/teatak/pudding-core/internal/audio/runtimeassets"
	"github.com/teatak/pudding-core/internal/audio/voice"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/event"
)

type desktopVoiceSubmitter struct {
	*engine.Engine
}

func (s desktopVoiceSubmitter) Submit(ctx context.Context, in engine.SubmitInput) (*engine.SubmitResult, error) {
	return s.Engine.Submit(engine.WithRequestSource(ctx, "desktop"), in)
}

func newVoiceRuntime(dir string, cfg *config.Manager, audioCfg config.AudioConfig, eng *engine.Engine, hub *event.Hub) (*voice.Service, *runtimeassets.Installer) {
	audioDriver := defaultCaptureDriver(audioCfg)
	var submitter voice.Submitter
	if eng != nil {
		submitter = desktopVoiceSubmitter{Engine: eng}
	}
	voiceService := voice.NewService(voice.ServiceConfig{
		Manager:   voice.NewManager(),
		Submitter: submitter,
		Events:    hub,
		Driver:    audioDriver,
		ASR:       defaultASR(dir, audioCfg),
		NewLiveInput: func(ctx context.Context) (voice.LiveInput, error) {
			current, err := cfg.Audio(ctx)
			if err != nil {
				return voice.LiveInput{}, err
			}
			detector := sherpaConfig(dir, current)
			vad, err := sherpaasr.NewLiveVAD(detector)
			if err != nil {
				return voice.LiveInput{}, err
			}
			return voice.LiveInput{VAD: vad, Preroll: detector.PrerollDuration, MinEnergy: current.ASR.VAD.MinEnergy}, nil
		},
		AEC:       defaultAEC(audioCfg, audioDriver),
		NS:        defaultNS(audioCfg, audioDriver),
		HomeDir:   dir,
		SaveAudio: audioCfg.ASRSaveAudio(),
		MinEnergy: audioCfg.ASR.VAD.MinEnergy,
	})
	audioRuntime := runtimeassets.NewInstaller(dir, func(ctx context.Context) error {
		currentAudio, err := cfg.Audio(ctx)
		if err != nil {
			return err
		}
		return voiceService.ReplaceASR(defaultASR(dir, currentAudio))
	})
	return voiceService, audioRuntime
}

func defaultASR(homeDir string, audioCfg config.AudioConfig) audioasr.Client {
	audioCfg = audioCfg.WithDefaults()
	if !audioCfg.ASREnabled() {
		slog.Info("daemon: asr disabled by config")
		return nil
	}
	cfg, ok := defaultSherpaConfig(homeDir, audioCfg)
	if !ok {
		slog.Warn("daemon: sherpa ASR models unavailable")
		return nil
	}
	client, err := sherpaasr.New(cfg)
	if err != nil {
		slog.Warn("daemon: sherpa ASR unavailable", "err", err)
		return nil
	}
	return client
}

func sherpaConfig(homeDir string, audioCfg config.AudioConfig) sherpaasr.Config {
	audioCfg = audioCfg.WithDefaults()
	asrCfg := audioCfg.ASR
	return sherpaasr.Config{
		ModelPath:                   resolveAudioPath(homeDir, asrCfg.ModelPath, "asr"),
		TokensPath:                  resolveAudioPath(homeDir, asrCfg.TokensPath, "asr"),
		VADModelPath:                resolveAudioPath(homeDir, asrCfg.VAD.ModelPath, "vad"),
		Language:                    asrCfg.Language,
		UseInverseTextNormalization: audioCfg.ASRUseITN(),
		VADThreshold:                asrCfg.VAD.Threshold,
		MinSilenceDuration:          time.Duration(asrCfg.VAD.MinSilenceMillis) * time.Millisecond,
		MinSpeechDuration:           time.Duration(asrCfg.VAD.MinSpeechMillis) * time.Millisecond,
		VADWindowSize:               asrCfg.VAD.WindowSize,
		PrerollDuration:             time.Duration(asrCfg.VAD.PrerollMillis) * time.Millisecond,
		Provider:                    asrCfg.Provider,
		NumThreads:                  asrCfg.NumThreads,
	}
}

func defaultSherpaConfig(homeDir string, audioCfg config.AudioConfig) (sherpaasr.Config, bool) {
	cfg := sherpaConfig(homeDir, audioCfg)
	asrCfg := audioCfg.WithDefaults().ASR
	if strings.ToLower(strings.TrimSpace(asrCfg.Engine)) != "sherpa-sensevoice" {
		slog.Warn("daemon: unsupported asr engine", "engine", asrCfg.Engine)
		return cfg, false
	}
	if fileExists(cfg.ModelPath) && fileExists(cfg.TokensPath) && fileExists(cfg.VADModelPath) {
		return cfg, true
	}
	return cfg, false
}

func resolveAudioPath(homeDir, raw, modelSubdir string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || filepath.IsAbs(raw) {
		return raw
	}
	clean := filepath.Clean(raw)
	if clean == "." {
		return ""
	}
	if strings.ContainsRune(clean, filepath.Separator) || strings.HasPrefix(clean, "runtime") {
		return filepath.Join(homeDir, clean)
	}
	return filepath.Join(homeDir, "runtime", "models", modelSubdir, clean)
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

//go:build !windows

package daemon

import (
	"context"
	"testing"

	"github.com/teatak/pudding-core/internal/audio/driver/portaudio"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/audio/voice"
	"github.com/teatak/pudding-core/internal/credentialstore/credentialtest"
	"github.com/teatak/pudding-core/internal/engine"
)

func TestNativeVoiceWiringKeepsCaptureAndInstaller(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultAudioConfig()
	driver := defaultCaptureDriver(cfg)
	if _, ok := driver.(*portaudio.Driver); !ok {
		t.Fatalf("native capture driver = %T", driver)
	}
	service, installer := newVoiceRuntime(dir, config.NewManager(dir).WithCredentialCipher(credentialtest.Cipher{}), cfg, nil, nil)
	if service == nil || installer == nil {
		t.Fatal("native voice runtime was removed")
	}
	t.Cleanup(func() { _ = service.Close() })
	if status := installer.Status(context.Background(), cfg); status.State == "unsupported" {
		t.Fatal("native voice marked unsupported")
	}
}

func TestDesktopVoiceSubmitterPreservesAudioCapability(t *testing.T) {
	var submitter voice.Submitter = desktopVoiceSubmitter{Engine: &engine.Engine{}}
	if _, ok := submitter.(voice.AudioInputCapability); !ok {
		t.Fatal("desktopVoiceSubmitter must preserve voice.AudioInputCapability")
	}
}

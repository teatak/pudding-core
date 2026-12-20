package daemon

import (
	"github.com/teatak/pudding-core/internal/audio/driver"
	"github.com/teatak/pudding-core/internal/audio/dsp/aec"
	"github.com/teatak/pudding-core/internal/audio/dsp/ns"
	"github.com/teatak/pudding-core/internal/config"
)

func defaultCaptureDriver(config.AudioConfig) driver.Driver { return &driver.Desktop{} }

// Electron processes the default device before forwarding PCM to Core.
func defaultAEC(config.AudioConfig, driver.Driver) aec.Processor { return nil }
func defaultNS(config.AudioConfig, driver.Driver) ns.Processor   { return nil }

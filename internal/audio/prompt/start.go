// Package prompt provides the built-in sounds used by the audio runtime.
package prompt

import (
	"encoding/binary"
	"errors"
	"math"

	"github.com/teatak/pudding-core/internal/audio/dsp/resample"
	"github.com/teatak/pudding-core/internal/audio/frame"
)

const startSampleRate = 24000

// Chime returns the 120 ms connection sound as 24 kHz mono PCM16.
// Finish before the Mac input route's 200 ms lead so the second half
// of a prompt can't enter either the VAD or its pre-roll.
func Chime() []byte {
	const n = startSampleRate * 120 / 1000
	data := make([]byte, n*2)
	for i := range n {
		v := math.Sin(2*math.Pi*740*float64(i)/startSampleRate) * math.Sin(math.Pi*float64(i)/n)
		binary.LittleEndian.PutUint16(data[i*2:], uint16(int16(v*2600)))
	}
	return data
}

// Start returns the input-start prompt in the requested playback format.
func Start(format frame.Format) (frame.PCM16, error) {
	if !format.Valid() {
		return frame.PCM16{}, errors.New("audio prompt: invalid output format")
	}
	// Keep writing through the original wireless route warm-up, but
	// only play the short chime before capture starts.
	const routeMillis = 1582
	data := make([]byte, startSampleRate*routeMillis/1000*2)
	copy(data, Chime())
	if format.SampleRate != startSampleRate {
		converter := resample.NewLinear(startSampleRate, format.SampleRate)
		data = converter.Process(data)
	}
	if format.Channels > 1 {
		data = duplicateMonoChannels(data, format.Channels)
	}
	return frame.PCM16{Format: format, Data: data}, nil
}

func duplicateMonoChannels(mono []byte, channels int) []byte {
	out := make([]byte, len(mono)*channels)
	for src := 0; src+1 < len(mono); src += 2 {
		dst := src * channels
		for channel := 0; channel < channels; channel++ {
			out[dst+channel*2] = mono[src]
			out[dst+channel*2+1] = mono[src+1]
		}
	}
	return out
}

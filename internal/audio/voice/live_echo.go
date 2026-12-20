package voice

import (
	"encoding/binary"
	"time"

	"github.com/teatak/pudding-core/internal/audio/frame"
)

// liveEcho is local to one call, protected by captureMu. WebRTC still does
// cancellation. A short waveform comparison guards against its residuals
// when playback restarts after a pause, before sending the VAD pre-roll.
type liveEcho struct {
	speaker, mic     []float64
	idle, loud, hold time.Duration
	attenuation      float64
}

const echoSamplesPerMS = 4

// Both signals are mono. Average groups of samples to compare at ~4 kHz.
// Keep 120 ms of mic and enough output to find a delayed copy.
func echoWindow(dst []float64, pcm frame.PCM16, ms int) []float64 {
	step := max(1, pcm.Format.SampleRate/(echoSamplesPerMS*1000))
	for data := pcm.Data; len(data) >= step*2; data = data[step*2:] {
		sum := 0
		for j := range step {
			sum += int(int16(binary.LittleEndian.Uint16(data[j*2:])))
		}
		dst = append(dst, float64(sum)/float64(step*32768))
	}
	return dst[max(0, len(dst)-ms*echoSamplesPerMS):]
}

func (e *liveEcho) played(f frame.PCM16) {
	e.idle = 0
	e.speaker = echoWindow(e.speaker, f, 480)
}

func (e *liveEcho) capture(raw frame.PCM16, loud, playing bool) {
	if len(e.speaker) == 0 {
		return
	}
	d := raw.Duration()
	if !playing {
		e.idle += d
		if e.idle >= 320*time.Millisecond {
			*e = liveEcho{}
			return
		}
	}
	// Compare the original mic waveform, before AEC and noise suppression
	// change its shape. Only cleaned audio can reach the uplink.
	e.mic = echoWindow(e.mic, raw, 120)
	e.hold = max(0, e.hold-d)
	if playing && loud {
		e.loud += d
		// Bridge short pauses without pumping the playback volume.
		if e.loud >= 40*time.Millisecond {
			e.hold = 800 * time.Millisecond
		}
	} else {
		e.loud = 0
	}
}

// Only check a potential interruption. Once the user has broken in, a
// quiet syllable must not close the gate. Compare normalized correlation
// at each delay, requiring a stronger match to reject louder speech.
func (e *liveEcho) matches(loud bool) bool {
	n := len(e.mic)
	if n < 40*echoSamplesPerMS || n > len(e.speaker) {
		return false
	}
	var micEnergy, refEnergy float64
	for i, x := range e.mic {
		micEnergy += x * x
		refEnergy += e.speaker[i] * e.speaker[i]
	}
	if micEnergy == 0 {
		return false
	}
	threshold := 0.72
	if !loud {
		threshold = 0.60
	}
	for start := 0; start+n <= len(e.speaker); start++ {
		if start > 0 {
			left, right := e.speaker[start-1], e.speaker[start+n-1]
			refEnergy += right*right - left*left
		}
		// Ignore playback below -40 dBFS or much weaker than the mic.
		if refEnergy < 0.0001*float64(n) || refEnergy < 0.75*micEnergy {
			continue
		}
		var dot float64
		for i, x := range e.speaker[start : start+n] {
			dot += x * e.mic[i]
		}
		if dot*dot >= threshold*threshold*micEnergy*refEnergy {
			return true
		}
	}
	return false
}

// Apply the ramp before both playback and AEC reference generation.
// Fade to half volume over 50 ms and return over 200 ms.
func (e *liveEcho) duck(f frame.PCM16) {
	if e.hold == 0 && e.attenuation == 0 {
		return
	}
	step := -0.5 / (0.2 * float64(f.Format.SampleRate))
	if e.hold > 0 {
		step = 0.5 / (0.05 * float64(f.Format.SampleRate))
	}
	for i := 0; i+1 < len(f.Data); i += 2 {
		e.attenuation = max(0, min(0.5, e.attenuation+step))
		v := int16(binary.LittleEndian.Uint16(f.Data[i:]))
		binary.LittleEndian.PutUint16(f.Data[i:], uint16(int16(float64(v)*(1-e.attenuation))))
	}
}

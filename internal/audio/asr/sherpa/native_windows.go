package sherpa

// #include "api_windows.h"
import "C"

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Upstream's Go package only links x86 Windows binaries. Both Windows
// architectures use the same versioned C API, loaded from beside puddingd.
var loadSherpa = sync.OnceValue(func() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dll, err := windows.LoadLibraryEx(filepath.Join(filepath.Dir(exe), "sherpa-onnx-c-api.dll"), 0, windows.LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR|windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	if err != nil {
		return err
	}
	if missing := C.bindSherpa(C.uintptr_t(dll)); missing != nil {
		windows.FreeLibrary(dll)
		return fmt.Errorf("sherpa: missing export %s", C.GoString(missing))
	}
	return nil
})

type detector struct {
	handle *C.SherpaOnnxVoiceActivityDetector
}
type recognizer struct {
	handle *C.SherpaOnnxOfflineRecognizer
}
type speechSegment struct {
	Start   int
	Samples []float32
}
type sentence struct{ Text, Lang, Emotion string }

func newDetector(cfg Config) *detector {
	if err := loadSherpa(); err != nil {
		slog.Error("sherpa: load Windows audio runtime", "err", err)
		return nil
	}
	path := C.CString(cfg.VADModelPath)
	defer C.free(unsafe.Pointer(path))
	config := C.SherpaOnnxVadModelConfig{
		silero_vad: C.SherpaOnnxSileroVadModelConfig{
			model:                path,
			threshold:            C.float(cfg.VADThreshold),
			window_size:          C.int32_t(cfg.VADWindowSize),
			min_silence_duration: C.float(cfg.MinSilenceDuration.Seconds()),
			min_speech_duration:  C.float(cfg.MinSpeechDuration.Seconds()),
		},
		sample_rate: expectedSampleRate,
		num_threads: 1,
	}
	handle := C.sherpaCreateVoiceActivityDetector(&config, defaultVADBufferSecs)
	if handle == nil {
		return nil
	}
	return &detector{handle}
}

func deleteDetector(v *detector) { C.sherpaDestroyVoiceActivityDetector(v.handle) }
func (v *detector) AcceptWaveform(samples []float32) {
	if len(samples) > 0 {
		C.sherpaVoiceActivityDetectorAcceptWaveform(v.handle, (*C.float)(&samples[0]), C.int32_t(len(samples)))
	}
}
func (v *detector) IsSpeech() bool { return C.sherpaVoiceActivityDetectorDetected(v.handle) != 0 }
func (v *detector) IsEmpty() bool  { return C.sherpaVoiceActivityDetectorEmpty(v.handle) != 0 }
func (v *detector) Reset()         { C.sherpaVoiceActivityDetectorReset(v.handle) }
func (v *detector) Pop()           { C.sherpaVoiceActivityDetectorPop(v.handle) }
func (v *detector) Front() *speechSegment {
	s := C.sherpaVoiceActivityDetectorFront(v.handle)
	if s == nil {
		return nil
	}
	defer C.sherpaDestroySpeechSegment(s)
	return &speechSegment{Start: int(s.start), Samples: append([]float32(nil), unsafe.Slice((*float32)(s.samples), int(s.n))...)}
}

// Client.Start always creates the detector before the recognizer.
func newRecognizer(cfg Config) *recognizer {
	model, lang := C.CString(cfg.ModelPath), C.CString(cfg.Language)
	tokens, provider := C.CString(cfg.TokensPath), C.CString(cfg.Provider)
	method := C.CString("greedy_search")
	defer C.free(unsafe.Pointer(model))
	defer C.free(unsafe.Pointer(lang))
	defer C.free(unsafe.Pointer(tokens))
	defer C.free(unsafe.Pointer(provider))
	defer C.free(unsafe.Pointer(method))
	config := C.SherpaOnnxOfflineRecognizerConfig{
		feat_config: C.SherpaOnnxFeatureConfig{sample_rate: expectedSampleRate, feature_dim: defaultFeatureDim},
		model_config: C.SherpaOnnxOfflineModelConfig{
			sense_voice: C.SherpaOnnxOfflineSenseVoiceModelConfig{model: model, language: lang, use_itn: C.int32_t(boolToInt(cfg.UseInverseTextNormalization))},
			tokens:      tokens, provider: provider, num_threads: C.int32_t(cfg.NumThreads),
		},
		decoding_method: method,
	}
	handle := C.sherpaCreateOfflineRecognizer(&config)
	if handle == nil {
		return nil
	}
	return &recognizer{handle}
}
func deleteRecognizer(r *recognizer) { C.sherpaDestroyOfflineRecognizer(r.handle) }
func (c *Client) decodeSamples(samples []float32) *sentence {
	c.decodeMu.Lock()
	defer c.decodeMu.Unlock()
	if c.recog == nil || len(samples) == 0 {
		return nil
	}
	stream := C.sherpaCreateOfflineStream(c.recog.handle)
	if stream == nil {
		return nil
	}
	defer C.sherpaDestroyOfflineStream(stream)
	C.sherpaAcceptWaveformOffline(stream, expectedSampleRate, (*C.float)(&samples[0]), C.int32_t(len(samples)))
	C.sherpaDecodeOfflineStream(c.recog.handle, stream)
	res := C.sherpaGetOfflineStreamResult(stream)
	if res == nil {
		return nil
	}
	defer C.sherpaDestroyOfflineRecognizerResult(res)
	return &sentence{C.GoString(res.text), C.GoString(res.lang), C.GoString(res.emotion)}
}

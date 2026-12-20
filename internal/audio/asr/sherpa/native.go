//go:build !windows

package sherpa

import sherpaonnx "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"

type detector = sherpaonnx.VoiceActivityDetector
type recognizer = sherpaonnx.OfflineRecognizer
type speechSegment = sherpaonnx.SpeechSegment

func deleteDetector(v *detector)     { sherpaonnx.DeleteVoiceActivityDetector(v) }
func deleteRecognizer(r *recognizer) { sherpaonnx.DeleteOfflineRecognizer(r) }

func newDetector(cfg Config) *sherpaonnx.VoiceActivityDetector {
	return sherpaonnx.NewVoiceActivityDetector(&sherpaonnx.VadModelConfig{
		SileroVad: sherpaonnx.SileroVadModelConfig{
			Model:              cfg.VADModelPath,
			Threshold:          float32(cfg.VADThreshold),
			MinSilenceDuration: float32(cfg.MinSilenceDuration.Seconds()),
			MinSpeechDuration:  float32(cfg.MinSpeechDuration.Seconds()),
			WindowSize:         cfg.VADWindowSize,
		},
		SampleRate: expectedSampleRate,
		NumThreads: 1,
	}, float32(defaultVADBufferSecs))
}

func newRecognizer(cfg Config) *recognizer {
	return sherpaonnx.NewOfflineRecognizer(&sherpaonnx.OfflineRecognizerConfig{
		FeatConfig: sherpaonnx.FeatureConfig{
			SampleRate: expectedSampleRate,
			FeatureDim: defaultFeatureDim,
		},
		ModelConfig: sherpaonnx.OfflineModelConfig{
			SenseVoice: sherpaonnx.OfflineSenseVoiceModelConfig{
				Model:                       cfg.ModelPath,
				Language:                    cfg.Language,
				UseInverseTextNormalization: boolToInt(cfg.UseInverseTextNormalization),
			},
			Tokens:     cfg.TokensPath,
			NumThreads: cfg.NumThreads,
			Provider:   cfg.Provider,
			Debug:      0,
		},
		DecodingMethod: "greedy_search",
	})
}

func (c *Client) decodeSamples(samples []float32) *sherpaonnx.OfflineRecognizerResult {
	c.decodeMu.Lock()
	defer c.decodeMu.Unlock()
	if c.recog == nil {
		return nil
	}
	stream := sherpaonnx.NewOfflineStream(c.recog)
	defer sherpaonnx.DeleteOfflineStream(stream)
	stream.AcceptWaveform(expectedSampleRate, samples)
	c.recog.Decode(stream)
	return stream.GetResult()
}

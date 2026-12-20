// C declarations extracted from sherpa-onnx v1.13.3 sherpa-onnx/c-api/c-api.h
// Copyright (c) 2023 Xiaomi Corporation. Apache-2.0.
// Keep the complete nested config layouts in sync with the bundled DLL.
#pragma once
#include <stdint.h>
#include <stdlib.h>
#include <windows.h>

typedef struct SherpaOnnxVoiceActivityDetector SherpaOnnxVoiceActivityDetector;
typedef struct SherpaOnnxSileroVadModelConfig {
  const char *model;
  float threshold;
  float min_silence_duration;
  float min_speech_duration;
  int32_t window_size;
  float max_speech_duration;
} SherpaOnnxSileroVadModelConfig;

typedef struct SherpaOnnxTenVadModelConfig {
  const char *model;
  float threshold;
  float min_silence_duration;
  float min_speech_duration;
  int32_t window_size;
  float max_speech_duration;
} SherpaOnnxTenVadModelConfig;

typedef struct SherpaOnnxVadModelConfig {
  SherpaOnnxSileroVadModelConfig silero_vad;
  int32_t sample_rate;
  int32_t num_threads;
  const char *provider;
  int32_t debug;
  SherpaOnnxTenVadModelConfig ten_vad;
} SherpaOnnxVadModelConfig;

typedef struct SherpaOnnxSpeechSegment {
  int32_t start;
  float *samples;
  int32_t n;
} SherpaOnnxSpeechSegment;

typedef struct SherpaOnnxOfflineRecognizer SherpaOnnxOfflineRecognizer;
typedef struct SherpaOnnxFeatureConfig {
  int32_t sample_rate;
  int32_t feature_dim;
} SherpaOnnxFeatureConfig;

typedef struct SherpaOnnxOfflineTransducerModelConfig {
  const char *encoder;
  const char *decoder;
  const char *joiner;
} SherpaOnnxOfflineTransducerModelConfig;

typedef struct SherpaOnnxOfflineParaformerModelConfig {
  const char *model;
} SherpaOnnxOfflineParaformerModelConfig;

typedef struct SherpaOnnxOfflineNemoEncDecCtcModelConfig {
  const char *model;
} SherpaOnnxOfflineNemoEncDecCtcModelConfig;

typedef struct SherpaOnnxOfflineWhisperModelConfig {
  const char *encoder;
  const char *decoder;
  const char *language;
  const char *task;
  int32_t tail_paddings;
  int32_t enable_token_timestamps;
  int32_t enable_segment_timestamps;
} SherpaOnnxOfflineWhisperModelConfig;

typedef struct SherpaOnnxOfflineTdnnModelConfig {
  const char *model;
} SherpaOnnxOfflineTdnnModelConfig;

typedef struct SherpaOnnxOfflineSenseVoiceModelConfig {
  const char *model;
  const char *language;
  int32_t use_itn;
} SherpaOnnxOfflineSenseVoiceModelConfig;

typedef struct SherpaOnnxOfflineMoonshineModelConfig {
  const char *preprocessor;
  const char *encoder;
  const char *uncached_decoder;
  const char *cached_decoder;
  const char *merged_decoder;
} SherpaOnnxOfflineMoonshineModelConfig;

typedef struct SherpaOnnxOfflineFireRedAsrModelConfig {
  const char *encoder;
  const char *decoder;
} SherpaOnnxOfflineFireRedAsrModelConfig;

typedef struct SherpaOnnxOfflineDolphinModelConfig {
  const char *model;
} SherpaOnnxOfflineDolphinModelConfig;

typedef struct SherpaOnnxOfflineZipformerCtcModelConfig {
  const char *model;
} SherpaOnnxOfflineZipformerCtcModelConfig;

typedef struct SherpaOnnxOfflineCanaryModelConfig {
  const char *encoder;
  const char *decoder;
  const char *src_lang;
  const char *tgt_lang;
  int32_t use_pnc;
} SherpaOnnxOfflineCanaryModelConfig;

typedef struct SherpaOnnxOfflineWenetCtcModelConfig {
  const char *model;
} SherpaOnnxOfflineWenetCtcModelConfig;

typedef struct SherpaOnnxOfflineOmnilingualAsrCtcModelConfig {
  const char *model;
} SherpaOnnxOfflineOmnilingualAsrCtcModelConfig;

typedef struct SherpaOnnxOfflineMedAsrCtcModelConfig {
  const char *model;
} SherpaOnnxOfflineMedAsrCtcModelConfig;

typedef struct SherpaOnnxOfflineFunASRNanoModelConfig {
  const char *encoder_adaptor;
  const char *llm;
  const char *embedding;
  const char *tokenizer;
  const char *system_prompt;
  const char *user_prompt;
  int32_t max_new_tokens;
  float temperature;
  float top_p;
  int32_t seed;
  const char *language;
  int32_t itn;
  const char *hotwords;
} SherpaOnnxOfflineFunASRNanoModelConfig;

typedef struct SherpaOnnxOfflineFireRedAsrCtcModelConfig {
  const char *model;
} SherpaOnnxOfflineFireRedAsrCtcModelConfig;

typedef struct SherpaOnnxOfflineQwen3ASRModelConfig {
  const char *conv_frontend;
  const char *encoder;
  const char *decoder;
  const char *tokenizer;
  int32_t max_total_len;
  int32_t max_new_tokens;
  float temperature;
  float top_p;
  int32_t seed;
  const char *hotwords;
} SherpaOnnxOfflineQwen3ASRModelConfig;

typedef struct SherpaOnnxOfflineCohereTranscribeModelConfig {
  const char *encoder;
  const char *decoder;
  const char *language;
  int32_t use_punct;
  int32_t use_itn;
} SherpaOnnxOfflineCohereTranscribeModelConfig;

typedef struct SherpaOnnxOfflineModelConfig {
  SherpaOnnxOfflineTransducerModelConfig transducer;
  SherpaOnnxOfflineParaformerModelConfig paraformer;
  SherpaOnnxOfflineNemoEncDecCtcModelConfig nemo_ctc;
  SherpaOnnxOfflineWhisperModelConfig whisper;
  SherpaOnnxOfflineTdnnModelConfig tdnn;
  const char *tokens;
  int32_t num_threads;
  int32_t debug;
  const char *provider;
  const char *model_type;
  const char *modeling_unit;
  const char *bpe_vocab;
  const char *telespeech_ctc;
  SherpaOnnxOfflineSenseVoiceModelConfig sense_voice;
  SherpaOnnxOfflineMoonshineModelConfig moonshine;
  SherpaOnnxOfflineFireRedAsrModelConfig fire_red_asr;
  SherpaOnnxOfflineDolphinModelConfig dolphin;
  SherpaOnnxOfflineZipformerCtcModelConfig zipformer_ctc;
  SherpaOnnxOfflineCanaryModelConfig canary;
  SherpaOnnxOfflineWenetCtcModelConfig wenet_ctc;
  SherpaOnnxOfflineOmnilingualAsrCtcModelConfig omnilingual;
  SherpaOnnxOfflineMedAsrCtcModelConfig medasr;
  SherpaOnnxOfflineFunASRNanoModelConfig funasr_nano;
  SherpaOnnxOfflineFireRedAsrCtcModelConfig fire_red_asr_ctc;
  SherpaOnnxOfflineQwen3ASRModelConfig qwen3_asr;
  SherpaOnnxOfflineCohereTranscribeModelConfig cohere_transcribe;
} SherpaOnnxOfflineModelConfig;

typedef struct SherpaOnnxOfflineLMConfig {
  const char *model;
  float scale;
} SherpaOnnxOfflineLMConfig;

typedef struct SherpaOnnxHomophoneReplacerConfig {
  const char *dict_dir;
  const char *lexicon;
  const char *rule_fsts;
} SherpaOnnxHomophoneReplacerConfig;

typedef struct SherpaOnnxOfflineRecognizerConfig {
  SherpaOnnxFeatureConfig feat_config;
  SherpaOnnxOfflineModelConfig model_config;
  SherpaOnnxOfflineLMConfig lm_config;
  const char *decoding_method;
  int32_t max_active_paths;
  const char *hotwords_file;
  float hotwords_score;
  const char *rule_fsts;
  const char *rule_fars;
  float blank_penalty;
  SherpaOnnxHomophoneReplacerConfig hr;
} SherpaOnnxOfflineRecognizerConfig;

typedef struct SherpaOnnxOfflineStream SherpaOnnxOfflineStream;
typedef struct SherpaOnnxOfflineRecognizerResult {
  const char *text;
  float *timestamps;
  int32_t count;
  const char *tokens;
  const char *const *tokens_arr;
  const char *json;
  const char *lang;
  const char *emotion;
  const char *event;
  float *durations;
  float *ys_log_probs;
  const float *segment_timestamps;
  const float *segment_durations;
  const char *segment_texts;
  const char *const *segment_texts_arr;
  int32_t segment_count;
} SherpaOnnxOfflineRecognizerResult;

static const SherpaOnnxVoiceActivityDetector * (*CreateVoiceActivityDetector)(const SherpaOnnxVadModelConfig *config, float buffer_size_in_seconds);
static void (*DestroyVoiceActivityDetector)( const SherpaOnnxVoiceActivityDetector *p);
static void (*VoiceActivityDetectorAcceptWaveform)( const SherpaOnnxVoiceActivityDetector *p, const float *samples, int32_t n);
static int32_t (*VoiceActivityDetectorDetected)( const SherpaOnnxVoiceActivityDetector *p);
static int32_t (*VoiceActivityDetectorEmpty)(const SherpaOnnxVoiceActivityDetector *p);
static void (*VoiceActivityDetectorPop)( const SherpaOnnxVoiceActivityDetector *p);
static const SherpaOnnxSpeechSegment * (*VoiceActivityDetectorFront)(const SherpaOnnxVoiceActivityDetector *p);
static void (*DestroySpeechSegment)( const SherpaOnnxSpeechSegment *p);
static void (*VoiceActivityDetectorReset)( const SherpaOnnxVoiceActivityDetector *p);
static const SherpaOnnxOfflineRecognizer * (*CreateOfflineRecognizer)( const SherpaOnnxOfflineRecognizerConfig *config);
static void (*DestroyOfflineRecognizer)( const SherpaOnnxOfflineRecognizer *recognizer);
static const SherpaOnnxOfflineStream *(*CreateOfflineStream)( const SherpaOnnxOfflineRecognizer *recognizer);
static void (*DestroyOfflineStream)( const SherpaOnnxOfflineStream *stream);
static void (*AcceptWaveformOffline)( const SherpaOnnxOfflineStream *stream, int32_t sample_rate, const float *samples, int32_t n);
static void (*DecodeOfflineStream)( const SherpaOnnxOfflineRecognizer *recognizer, const SherpaOnnxOfflineStream *stream);
static const SherpaOnnxOfflineRecognizerResult * (*GetOfflineStreamResult)(const SherpaOnnxOfflineStream *stream);
static void (*DestroyOfflineRecognizerResult)( const SherpaOnnxOfflineRecognizerResult *r);

// Load at first use. A missing audio runtime must not prevent daemon startup.
static const char *bindSherpa(uintptr_t dll) {
#define RESOLVE(name) if (!(name = (__typeof__(name))GetProcAddress((HMODULE)dll, "SherpaOnnx" #name))) return #name
  RESOLVE(CreateVoiceActivityDetector);
  RESOLVE(DestroyVoiceActivityDetector);
  RESOLVE(VoiceActivityDetectorAcceptWaveform);
  RESOLVE(VoiceActivityDetectorDetected);
  RESOLVE(VoiceActivityDetectorEmpty);
  RESOLVE(VoiceActivityDetectorPop);
  RESOLVE(VoiceActivityDetectorFront);
  RESOLVE(DestroySpeechSegment);
  RESOLVE(VoiceActivityDetectorReset);
  RESOLVE(CreateOfflineRecognizer);
  RESOLVE(DestroyOfflineRecognizer);
  RESOLVE(CreateOfflineStream);
  RESOLVE(DestroyOfflineStream);
  RESOLVE(AcceptWaveformOffline);
  RESOLVE(DecodeOfflineStream);
  RESOLVE(GetOfflineStreamResult);
  RESOLVE(DestroyOfflineRecognizerResult);
#undef RESOLVE
  return NULL;
}

static inline const SherpaOnnxVoiceActivityDetector * sherpaCreateVoiceActivityDetector(const SherpaOnnxVadModelConfig *config, float buffer_size_in_seconds) { return CreateVoiceActivityDetector(config, buffer_size_in_seconds); }
static inline void sherpaDestroyVoiceActivityDetector( const SherpaOnnxVoiceActivityDetector *p) { DestroyVoiceActivityDetector(p); }
static inline void sherpaVoiceActivityDetectorAcceptWaveform( const SherpaOnnxVoiceActivityDetector *p, const float *samples, int32_t n) { VoiceActivityDetectorAcceptWaveform(p, samples, n); }
static inline int32_t sherpaVoiceActivityDetectorDetected( const SherpaOnnxVoiceActivityDetector *p) { return VoiceActivityDetectorDetected(p); }
static inline int32_t sherpaVoiceActivityDetectorEmpty(const SherpaOnnxVoiceActivityDetector *p) { return VoiceActivityDetectorEmpty(p); }
static inline void sherpaVoiceActivityDetectorPop( const SherpaOnnxVoiceActivityDetector *p) { VoiceActivityDetectorPop(p); }
static inline const SherpaOnnxSpeechSegment * sherpaVoiceActivityDetectorFront(const SherpaOnnxVoiceActivityDetector *p) { return VoiceActivityDetectorFront(p); }
static inline void sherpaDestroySpeechSegment( const SherpaOnnxSpeechSegment *p) { DestroySpeechSegment(p); }
static inline void sherpaVoiceActivityDetectorReset( const SherpaOnnxVoiceActivityDetector *p) { VoiceActivityDetectorReset(p); }
static inline const SherpaOnnxOfflineRecognizer * sherpaCreateOfflineRecognizer( const SherpaOnnxOfflineRecognizerConfig *config) { return CreateOfflineRecognizer(config); }
static inline void sherpaDestroyOfflineRecognizer( const SherpaOnnxOfflineRecognizer *recognizer) { DestroyOfflineRecognizer(recognizer); }
static inline const SherpaOnnxOfflineStream *sherpaCreateOfflineStream( const SherpaOnnxOfflineRecognizer *recognizer) { return CreateOfflineStream(recognizer); }
static inline void sherpaDestroyOfflineStream( const SherpaOnnxOfflineStream *stream) { DestroyOfflineStream(stream); }
static inline void sherpaAcceptWaveformOffline( const SherpaOnnxOfflineStream *stream, int32_t sample_rate, const float *samples, int32_t n) { AcceptWaveformOffline(stream, sample_rate, samples, n); }
static inline void sherpaDecodeOfflineStream( const SherpaOnnxOfflineRecognizer *recognizer, const SherpaOnnxOfflineStream *stream) { DecodeOfflineStream(recognizer, stream); }
static inline const SherpaOnnxOfflineRecognizerResult * sherpaGetOfflineStreamResult(const SherpaOnnxOfflineStream *stream) { return GetOfflineStreamResult(stream); }
static inline void sherpaDestroyOfflineRecognizerResult( const SherpaOnnxOfflineRecognizerResult *r) { DestroyOfflineRecognizerResult(r); }

package ai

import (
	"context"
	"io"
)

// Embedder turns text into vectors.
type Embedder interface {
	Embed(ctx context.Context, in []string, o ...EmbedOption) (Embeddings, error)
}

// Embeddings are the vectors of an Embed call, in input order.
type Embeddings struct {
	Vectors [][]float32
	Usage   Usage
}

// EmbedOption configures one Embed call.
type EmbedOption func(*EmbedConfig)

// EmbedConfig is what EmbedOptions set. Drivers read it with
// NewEmbedConfig.
type EmbedConfig struct {
	// Dimensions asks for shorter vectors where the model supports it.
	Dimensions int
	// Task is a provider hint such as "RETRIEVAL_QUERY" (Gemini).
	Task string
}

// WithDimensions asks for vectors of n dimensions.
func WithDimensions(n int) EmbedOption { return func(c *EmbedConfig) { c.Dimensions = n } }

// WithEmbedTask passes a task hint to providers that take one.
func WithEmbedTask(task string) EmbedOption { return func(c *EmbedConfig) { c.Task = task } }

// NewEmbedConfig applies opts.
func NewEmbedConfig(opts ...EmbedOption) EmbedConfig {
	var c EmbedConfig
	for _, o := range opts {
		o(&c)
	}
	return c
}

// ImageGenerator makes images from a prompt.
type ImageGenerator interface {
	GenerateImage(ctx context.Context, p ImagePrompt) (*GeneratedImage, error)
}

// ImagePrompt describes an image to make.
type ImagePrompt struct {
	Prompt string
	// Size is a provider size such as "1024x1024"; "" is the default.
	Size string
	// Quality is a provider quality such as "high"; "" is the default.
	Quality string
}

// GeneratedImage is a made image.
type GeneratedImage struct {
	Data     []byte
	MIMEType string
	// RevisedPrompt is the prompt the provider actually used, when it
	// reports one.
	RevisedPrompt string
}

// SpeechGenerator turns text into audio.
type SpeechGenerator interface {
	Speak(ctx context.Context, text string, o ...SpeechOption) (io.ReadCloser, error)
}

// SpeechOption configures one Speak call.
type SpeechOption func(*SpeechConfig)

// SpeechConfig is what SpeechOptions set.
type SpeechConfig struct {
	Voice string
	// Format is the audio format, such as "mp3" or "wav".
	Format       string
	Instructions string
}

// WithVoice picks the voice.
func WithVoice(v string) SpeechOption { return func(c *SpeechConfig) { c.Voice = v } }

// WithAudioFormat picks the audio format.
func WithAudioFormat(f string) SpeechOption { return func(c *SpeechConfig) { c.Format = f } }

// WithSpeechInstructions tells the voice how to speak.
func WithSpeechInstructions(s string) SpeechOption {
	return func(c *SpeechConfig) { c.Instructions = s }
}

// NewSpeechConfig applies opts.
func NewSpeechConfig(opts ...SpeechOption) SpeechConfig {
	var c SpeechConfig
	for _, o := range opts {
		o(&c)
	}
	return c
}

// Transcriber turns audio into text.
type Transcriber interface {
	Transcribe(ctx context.Context, audio io.Reader, o ...TranscribeOption) (*Transcript, error)
}

// TranscribeOption configures one Transcribe call.
type TranscribeOption func(*TranscribeConfig)

// TranscribeConfig is what TranscribeOptions set.
type TranscribeConfig struct {
	// Filename names the upload; its extension tells the format.
	Filename string
	Language string
	Prompt   string
}

// WithFilename names the audio upload, such as "call.mp3".
func WithFilename(name string) TranscribeOption {
	return func(c *TranscribeConfig) { c.Filename = name }
}

// WithLanguage gives the spoken language as ISO-639-1.
func WithLanguage(lang string) TranscribeOption {
	return func(c *TranscribeConfig) { c.Language = lang }
}

// NewTranscribeConfig applies opts.
func NewTranscribeConfig(opts ...TranscribeOption) TranscribeConfig {
	var c TranscribeConfig
	for _, o := range opts {
		o(&c)
	}
	return c
}

// Transcript is the text of some audio.
type Transcript struct {
	Text     string
	Language string
}

// Reranker orders documents by relevance to a query.
type Reranker interface {
	Rerank(ctx context.Context, query string, docs []string, topN int) ([]Ranked, error)
}

// Ranked is one reranked document.
type Ranked struct {
	// Index is the document's position in the input.
	Index int
	Score float64
}

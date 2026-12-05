package openai

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/internal/wire"
)

// EmbeddingModel returns an ai.Embedder for model id, such as
// "text-embedding-3-small".
func (c *Client) EmbeddingModel(id string) *EmbeddingModel { return &EmbeddingModel{c: c, id: id} }

// EmbeddingModel is an OpenAI embedding model.
type EmbeddingModel struct {
	c  *Client
	id string
}

// Embed returns one vector per input string.
func (e *EmbeddingModel) Embed(ctx context.Context, in []string, opts ...ai.EmbedOption) (ai.Embeddings, error) {
	cfg := ai.NewEmbedConfig(opts...)
	body := map[string]any{"model": e.id, "input": in, "encoding_format": "float"}
	if cfg.Dimensions > 0 {
		body["dimensions"] = cfg.Dimensions
	}
	res, err := e.c.post(ctx, "/embeddings", e.id, body)
	if err != nil {
		return ai.Embeddings{}, err
	}
	var out struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
		} `json:"usage"`
	}
	if _, err := wire.DecodeJSON(res, &out); err != nil {
		return ai.Embeddings{}, err
	}
	vecs := make([][]float32, len(in))
	for _, d := range out.Data {
		if d.Index < 0 || d.Index >= len(vecs) {
			return ai.Embeddings{}, fmt.Errorf("openai: embedding index %d out of range", d.Index)
		}
		vecs[d.Index] = d.Embedding
	}
	return ai.Embeddings{Vectors: vecs, Usage: ai.Usage{Input: out.Usage.PromptTokens}}, nil
}

// ImageModel returns an ai.ImageGenerator for model id, such as
// "gpt-image-1".
func (c *Client) ImageModel(id string) *ImageModel { return &ImageModel{c: c, id: id} }

// ImageModel is an OpenAI image model.
type ImageModel struct {
	c  *Client
	id string
}

// GenerateImage makes one image.
func (im *ImageModel) GenerateImage(ctx context.Context, p ai.ImagePrompt) (*ai.GeneratedImage, error) {
	body := map[string]any{"model": im.id, "prompt": p.Prompt, "n": 1}
	if p.Size != "" {
		body["size"] = p.Size
	}
	if p.Quality != "" {
		body["quality"] = p.Quality
	}
	if strings.HasPrefix(im.id, "dall-e") {
		body["response_format"] = "b64_json"
	}
	res, err := im.c.post(ctx, "/images/generations", im.id, body)
	if err != nil {
		return nil, err
	}
	var out struct {
		Data []struct {
			B64JSON       string `json:"b64_json"`
			RevisedPrompt string `json:"revised_prompt"`
		} `json:"data"`
		OutputFormat string `json:"output_format"`
	}
	if _, err := wire.DecodeJSON(res, &out); err != nil {
		return nil, err
	}
	if len(out.Data) == 0 {
		return nil, fmt.Errorf("openai: no image returned: %w", wire.ErrNoBody)
	}
	data, err := base64.StdEncoding.DecodeString(out.Data[0].B64JSON)
	if err != nil {
		return nil, fmt.Errorf("openai: decode image: %w", err)
	}
	return &ai.GeneratedImage{Data: data, MIMEType: "image/" + cmp.Or(out.OutputFormat, "png"), RevisedPrompt: out.Data[0].RevisedPrompt}, nil
}

// SpeechModel returns an ai.SpeechGenerator for model id, such as
// "gpt-4o-mini-tts".
func (c *Client) SpeechModel(id string) *SpeechModel { return &SpeechModel{c: c, id: id} }

// SpeechModel is an OpenAI text-to-speech model.
type SpeechModel struct {
	c  *Client
	id string
}

// Speak returns the audio of text. The default voice is "alloy" and the
// default format "mp3". The caller closes the reader.
func (s *SpeechModel) Speak(ctx context.Context, text string, opts ...ai.SpeechOption) (io.ReadCloser, error) {
	cfg := ai.NewSpeechConfig(opts...)
	body := map[string]any{"model": s.id, "input": text, "voice": cmp.Or(cfg.Voice, "alloy"), "response_format": cmp.Or(cfg.Format, "mp3")}
	if cfg.Instructions != "" {
		body["instructions"] = cfg.Instructions
	}
	res, err := s.c.post(ctx, "/audio/speech", s.id, body)
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

// TranscriptionModel returns an ai.Transcriber for model id, such as
// "gpt-4o-transcribe".
func (c *Client) TranscriptionModel(id string) *TranscriptionModel {
	return &TranscriptionModel{c: c, id: id}
}

// TranscriptionModel is an OpenAI speech-to-text model.
type TranscriptionModel struct {
	c  *Client
	id string
}

// Transcribe returns the text of audio. Name the upload with
// ai.WithFilename so the format is known; the default is "audio.mp3".
func (t *TranscriptionModel) Transcribe(ctx context.Context, audio io.Reader, opts ...ai.TranscribeOption) (*ai.Transcript, error) {
	cfg := ai.NewTranscribeConfig(opts...)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", cmp.Or(cfg.Filename, "audio.mp3"))
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(fw, audio); err != nil {
		return nil, err
	}
	fields := map[string]string{"model": t.id, "response_format": "json", "language": cfg.Language, "prompt": cfg.Prompt}
	for _, k := range []string{"model", "response_format", "language", "prompt"} {
		if fields[k] == "" {
			continue
		}
		if err := mw.WriteField(k, fields[k]); err != nil {
			return nil, err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	res, err := wire.Do(ctx, t.c.http, http.MethodPost, t.c.baseURL+"/audio/transcriptions", t.c.headers(), mw.FormDataContentType(), &buf, func(status int, h http.Header, b []byte) error {
		return wire.StatusError(t.c.name, t.id, status, h, b)
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Text     string `json:"text"`
		Language string `json:"language"`
	}
	if _, err := wire.DecodeJSON(res, &out); err != nil {
		return nil, err
	}
	return &ai.Transcript{Text: out.Text, Language: cmp.Or(out.Language, cfg.Language)}, nil
}

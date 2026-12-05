package einoadapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func sseResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"req-vision-1"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestModelTransportEncodesBase64ImageAndAllowsLargeMultimodalBody(t *testing.T) {
	// Two 2.5 MiB images -> ~6.7 MiB base64 JSON body (> 4 MiB text limit).
	imgA := bytes.Repeat([]byte{0x89, 0x50, 0x4e, 0x47}, (2500*1024)/4)
	imgB := bytes.Repeat([]byte{0xff, 0xd8, 0xff, 0xe0}, (2500*1024)/4)
	sumA := sha256.Sum256(imgA)
	sumB := sha256.Sum256(imgB)
	idA := uuid.NewString()
	idB := uuid.NewString()

	var capturedBody []byte
	transport := &ModelTransport{
		Base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var err error
			capturedBody, err = io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			return sseResponse(200, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"saw two images\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3000,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n"), nil
		}),
		ImageLoader: func(_ context.Context, _ run.Snapshot, img run.ImagePart) ([]byte, error) {
			switch img.Ref.ObjectID {
			case idA:
				return imgA, nil
			case idB:
				return imgB, nil
			default:
				return nil, storage.ErrBlobNotFound
			}
		},
	}

	s := run.Snapshot{
		SpaceID:   storage.NewShortID(),
		SessionID: storage.NewShortID(),
		ID:        storage.NewShortID(),
		Definition: run.Definition{
			OutputTokens: 256,
			Model:        run.ModelConfig{Endpoint: "https://ark.invalid/api/v3", ModelID: "doubao-vision"},
		},
	}
	p := run.Prepared{
		Spec: run.ProjectionSpec{Purpose: "task"},
		Messages: []run.Message{
			{Role: "system", Content: "you are a visual assistant"},
			{
				Role:    "user",
				Content: "compare these two",
				Parts: []run.ContentPart{
					{Type: "text", Text: "compare these two"},
					{Type: "image", Image: &run.ImagePart{
						AttachmentID: uuid.NewString(), MediaType: "image/png", Path: "images/" + idA + ".png",
						Size: int64(len(imgA)), Width: 1280, Height: 720,
						Ref: storage.Ref{Role: "attachment", ObjectID: idA, SHA256: hex.EncodeToString(sumA[:])},
					}},
					{Type: "image", Image: &run.ImagePart{
						AttachmentID: uuid.NewString(), MediaType: "image/jpeg", Path: "images/" + idB + ".jpg",
						Size: int64(len(imgB)), Width: 1024, Height: 1024,
						Ref: storage.Ref{Role: "attachment", ObjectID: idB, SHA256: hex.EncodeToString(sumB[:])},
					}},
				},
			},
		},
	}

	reply, err := transport.Stream(context.Background(), s, p, "secret", func(string) error { return nil })
	if err != nil {
		t.Fatalf("multimodal Stream failed: %v", err)
	}
	if reply.Message.Content != "saw two images" {
		t.Fatalf("unexpected reply: %q", reply.Message.Content)
	}
	if len(capturedBody) <= 4<<20 {
		t.Fatalf("expected multimodal body > 4 MiB, got %d bytes", len(capturedBody))
	}

	var wireReq struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(capturedBody, &wireReq); err != nil {
		t.Fatalf("invalid wire JSON: %v", err)
	}
	if len(wireReq.Messages) != 2 {
		t.Fatalf("messages len = %d, want 2", len(wireReq.Messages))
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL *struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(wireReq.Messages[1].Content, &parts); err != nil {
		t.Fatalf("expected user content array, got: %v", err)
	}
	if len(parts) != 3 {
		t.Fatalf("parts len = %d, want 3", len(parts))
	}
	if parts[0].Type != "text" || parts[0].Text != "compare these two" {
		t.Fatalf("unexpected text part: %+v", parts[0])
	}
	wantA := "data:image/png;base64," + base64.StdEncoding.EncodeToString(imgA)
	wantB := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(imgB)
	if parts[1].Type != "image_url" || parts[1].ImageURL == nil || parts[1].ImageURL.URL != wantA {
		t.Fatal("first image base64 data URL mismatch")
	}
	if parts[2].Type != "image_url" || parts[2].ImageURL == nil || parts[2].ImageURL.URL != wantB {
		t.Fatal("second image base64 data URL mismatch")
	}
}

func TestModelTransportDetectsVisionUnsupportedError(t *testing.T) {
	imgBytes := []byte("small-png")
	id := uuid.NewString()
	transport := &ModelTransport{
		Base: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return sseResponse(400, `{"error":{"code":"InvalidParameter","message":"This model does not support image input"}}`), nil
		}),
		ImageLoader: func(_ context.Context, _ run.Snapshot, _ run.ImagePart) ([]byte, error) {
			return imgBytes, nil
		},
	}
	s := run.Snapshot{
		Definition: run.Definition{
			OutputTokens: 256,
			Model:        run.ModelConfig{Endpoint: "https://ark.invalid/api/v3", ModelID: "text-only"},
		},
	}
	p := run.Prepared{
		Spec: run.ProjectionSpec{Purpose: "task"},
		Messages: []run.Message{{
			Role: "user",
			Parts: []run.ContentPart{{
				Type:  "image",
				Image: &run.ImagePart{MediaType: "image/png", Ref: storage.Ref{ObjectID: id, SHA256: strings.Repeat("a", 64)}},
			}},
		}},
	}
	_, err := transport.Stream(context.Background(), s, p, "secret", func(string) error { return nil })
	if !errors.Is(err, run.ErrVisionUnsupported) {
		t.Fatalf("expected run.ErrVisionUnsupported, got %v", err)
	}
}

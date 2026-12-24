package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/imalimin/mass/pkg/harness/core"
)

type responsesRoundTripFunc func(*http.Request) (*http.Response, error)

func (f responsesRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func sseHTTPResponse(status int, reqID, body string) *http.Response {
	h := make(http.Header)
	h.Set("Content-Type", "text/event-stream")
	if reqID != "" {
		h.Set("X-Request-Id", reqID)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestResponsesClientStreamingReasoningToolCallsAndStatelessRoundTrip(t *testing.T) {
	var capturedBodies []map[string]any
	callNum := 0

	rt := responsesRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://api.example.test/v1/responses" {
			t.Errorf("unexpected URL %q", r.URL.String())
			return sseHTTPResponse(http.StatusNotFound, "", ""), nil
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Errorf("unexpected Authorization header %q", got)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			return sseHTTPResponse(http.StatusBadRequest, "", ""), nil
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("unmarshal request body: %v", err)
			return sseHTTPResponse(http.StatusBadRequest, "", ""), nil
		}
		capturedBodies = append(capturedBodies, body)
		callNum++

		if callNum == 1 {
			return sseHTTPResponse(http.StatusOK, "req-1", strings.Join([]string{
				`event: response.created`,
				`data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`,
				``,
				`event: response.output_item.added`,
				`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}}`,
				``,
				`event: response.reasoning_summary_text.delta`,
				`data: {"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"Inspecting app.go"}`,
				``,
				`event: response.output_item.done`,
				`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"Inspecting app.go"}],"encrypted_content":"enc_blob_xyz"}}`,
				``,
				`event: response.output_item.added`,
				`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`,
				``,
				`event: response.output_text.delta`,
				`data: {"type":"response.output_text.delta","output_index":1,"delta":"Let me check."}`,
				``,
				`event: response.output_item.done`,
				`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"Let me check."}]}}`,
				``,
				`event: response.output_item.added`,
				`data: {"type":"response.output_item.added","output_index":2,"item":{"id":"fc_1","type":"function_call","call_id":"call_abc","name":"read_file","arguments":""}}`,
				``,
				`event: response.function_call_arguments.delta`,
				`data: {"type":"response.function_call_arguments.delta","output_index":2,"delta":"{\"path\":"}`,
				``,
				`event: response.function_call_arguments.delta`,
				`data: {"type":"response.function_call_arguments.delta","output_index":2,"delta":"\"app.go\"}"}`,
				``,
				`event: response.output_item.done`,
				`data: {"type":"response.output_item.done","output_index":2,"item":{"id":"fc_1","type":"function_call","call_id":"call_abc","name":"read_file","arguments":"{\"path\":\"app.go\"}"}}`,
				``,
				`event: response.completed`,
				`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":120,"input_tokens_details":{"cached_tokens":64},"output_tokens":45,"output_tokens_details":{"reasoning_tokens":15}}}}`,
				``,
			}, "\n")), nil
		}

		return sseHTTPResponse(http.StatusOK, "req-2", strings.Join([]string{
			`event: response.created`,
			`data: {"type":"response.created","response":{"id":"resp_2","status":"in_progress"}}`,
			``,
			`event: response.output_text.delta`,
			`data: {"type":"response.output_text.delta","output_index":0,"delta":"All good."}`,
			``,
			`event: response.completed`,
			`data: {"type":"response.completed","response":{"id":"resp_2","status":"completed","usage":{"input_tokens":180,"output_tokens":12}}}`,
			``,
		}, "\n")), nil
	})

	client := &ResponsesClient{
		Base: rt,
		Credentials: func(context.Context) (string, string, error) {
			return "sk-test", "https://api.example.test/v1", nil
		},
	}

	var streamedText, streamedReason strings.Builder
	req1 := core.ModelRequest{
		Model: core.ModelConfig{
			Provider:        ProviderResponses,
			ModelID:         "gpt-5",
			MaxOutputTokens: 2048,
			Temperature:     0.7,
			ReasoningEffort: "medium",
		},
		CacheKey: "sess-123",
		Messages: []core.Message{
			{Role: "system", Content: "You are helpful."},
			{Role: "user", Content: "Check app.go"},
		},
		Tools: []core.ToolSpec{{
			Name:        "read_file",
			Description: "Read a file",
			Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		}},
	}
	reply1, err := client.Stream(context.Background(), req1, func(d core.TextDelta) error {
		streamedText.WriteString(d.Text)
		streamedReason.WriteString(d.Reasoning)
		return nil
	})
	if err != nil {
		t.Fatalf("Stream #1 failed: %v", err)
	}

	// Verify request #1 wire shape.
	b1 := capturedBodies[0]
	if b1["store"] != false || b1["stream"] != true || b1["instructions"] != "You are helpful." {
		t.Fatalf("unexpected top-level fields: %+v", b1)
	}
	if b1["prompt_cache_key"] != "sess-123" || b1["max_output_tokens"] != float64(2048) {
		t.Fatalf("unexpected cache/token fields: %+v", b1)
	}
	if _, hasTemp := b1["temperature"]; hasTemp {
		t.Fatalf("temperature should be omitted when ReasoningEffort is set: %+v", b1)
	}
	toolsWire, _ := b1["tools"].([]any)
	if len(toolsWire) != 1 || toolsWire[0].(map[string]any)["name"] != "read_file" {
		t.Fatalf("expected flat function tool definition, got %+v", b1["tools"])
	}

	// Verify parsed reply #1.
	if reply1.FinishReason != "tool_calls" || reply1.Message.Content != "Let me check." {
		t.Fatalf("unexpected reply1: %+v", reply1)
	}
	if streamedText.String() != "Let me check." || streamedReason.String() != "Inspecting app.go" {
		t.Fatalf("unexpected deltas: text=%q reason=%q", streamedText.String(), streamedReason.String())
	}
	if len(reply1.Message.ToolCalls) != 1 || reply1.Message.ToolCalls[0].ID != "call_abc" || reply1.Message.ToolCalls[0].NativeID != "call_abc" || reply1.Message.ToolCalls[0].Arguments != `{"path":"app.go"}` {
		t.Fatalf("unexpected tool calls: %+v", reply1.Message.ToolCalls)
	}
	if reply1.Usage.Input == nil || *reply1.Usage.Input != 120 || reply1.Usage.CacheRead == nil || *reply1.Usage.CacheRead != 64 ||
		reply1.Usage.Output == nil || *reply1.Usage.Output != 45 || reply1.Usage.ReasoningTokens == nil || *reply1.Usage.ReasoningTokens != 15 {
		t.Fatalf("unexpected usage: %+v", reply1.Usage)
	}

	// Step #2: feed assistant Native items + function_call_output back to verify stateless replay.
	req2 := req1
	req2.Messages = append(req2.Messages, reply1.Message, core.Message{
		Role:       "tool",
		ToolCallID: "call_abc",
		Content:    `{"content":"package main"}`,
	})
	reply2, err := client.Stream(context.Background(), req2, nil)
	if err != nil {
		t.Fatalf("Stream #2 failed: %v", err)
	}
	if reply2.FinishReason != "stop" || reply2.Message.Content != "All good." {
		t.Fatalf("unexpected reply2: %+v", reply2)
	}
	input2, _ := capturedBodies[1]["input"].([]any)
	// Expected input items: user message, reasoning(enc_blob_xyz), assistant message, function_call, function_call_output.
	if len(input2) != 5 {
		raw, _ := json.Marshal(input2)
		t.Fatalf("expected 5 input items on round-trip, got %d: %s", len(input2), raw)
	}
	if input2[1].(map[string]any)["type"] != "reasoning" || input2[1].(map[string]any)["encrypted_content"] != "enc_blob_xyz" {
		t.Fatalf("expected encrypted reasoning item replayed at index 1, got %+v", input2[1])
	}
	if input2[4].(map[string]any)["type"] != "function_call_output" || input2[4].(map[string]any)["call_id"] != "call_abc" {
		t.Fatalf("expected function_call_output at index 4, got %+v", input2[4])
	}
}

func TestResponsesClientMultimodalImagesAndErrorHandling(t *testing.T) {
	newClient := func(fn responsesRoundTripFunc) *ResponsesClient {
		return &ResponsesClient{
			Base: fn,
			Credentials: func(context.Context) (string, string, error) {
				return "k", "https://api.example.test/v1", nil
			},
		}
	}

	t.Run("multimodal_user_and_tool_images", func(t *testing.T) {
		var body map[string]any
		c := newClient(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			return sseHTTPResponse(http.StatusOK, "req-mm",
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"seen\"}]}]}}\n\n",
			), nil
		})
		reply, err := c.Stream(context.Background(), core.ModelRequest{
			Model: core.ModelConfig{ModelID: "gpt-4.1", Temperature: 0.2},
			Messages: []core.Message{
				{
					Role: "user",
					Parts: []core.ContentPart{
						{Type: "text", Text: "Look"},
						{Type: "image", Image: &core.ImagePart{MediaType: "image/png", Detail: "high"}},
					},
				},
				{
					Role:       "tool",
					ToolCallID: "call_img",
					Parts: []core.ContentPart{
						{Type: "text", Text: "screenshot"},
						{Type: "image", Image: &core.ImagePart{MediaType: "image/png"}},
					},
				},
			},
			LoadImage: func(context.Context, core.ImagePart) ([]byte, error) { return []byte("PNG"), nil },
		}, nil)
		if err != nil || reply.Message.Content != "seen" {
			t.Fatalf("unexpected multimodal result: reply=%+v err=%v", reply, err)
		}
		if body["temperature"] != 0.2 {
			t.Fatalf("expected temperature=0.2 when ReasoningEffort is empty, got %v", body["temperature"])
		}
		input := body["input"].([]any)
		userParts := input[0].(map[string]any)["content"].([]any)
		imgPart := userParts[1].(map[string]any)
		if imgPart["type"] != "input_image" || !strings.HasPrefix(imgPart["image_url"].(string), "data:image/png;base64,") {
			t.Fatalf("unexpected input_image wire format: %+v", imgPart)
		}
		toolOut := input[1].(map[string]any)
		if toolOut["type"] != "function_call_output" || len(toolOut["output"].([]any)) != 2 {
			t.Fatalf("unexpected multimodal function_call_output: %+v", toolOut)
		}
	})

	t.Run("incomplete_max_output_tokens_maps_to_length", func(t *testing.T) {
		c := newClient(func(*http.Request) (*http.Response, error) {
			return sseHTTPResponse(http.StatusOK, "req-inc",
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"partial\"}\n\n"+
					"event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"r_inc\",\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n\n",
			), nil
		})
		reply, err := c.Stream(context.Background(), core.ModelRequest{
			Model:    core.ModelConfig{ModelID: "gpt-5"},
			Messages: []core.Message{{Role: "user", Content: "hi"}},
		}, nil)
		if err != nil || reply.FinishReason != "length" || reply.Message.Content != "partial" {
			t.Fatalf("expected FinishReason=length, got reply=%+v err=%v", reply, err)
		}
	})

	t.Run("premature_eof_returns_protocol_error", func(t *testing.T) {
		c := newClient(func(*http.Request) (*http.Response, error) {
			return sseHTTPResponse(http.StatusOK, "req-eof",
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"cut off\"}\n\n",
			), nil
		})
		_, err := c.Stream(context.Background(), core.ModelRequest{
			Model:    core.ModelConfig{ModelID: "gpt-5"},
			Messages: []core.Message{{Role: "user", Content: "hi"}},
		}, nil)
		if !errors.Is(err, core.ErrProtocol) || !strings.Contains(err.Error(), "missing terminal response event") {
			t.Fatalf("expected ErrProtocol with missing terminal event reason on premature EOF, got %v", err)
		}
	})

	t.Run("invalid_sse_json_includes_subreason", func(t *testing.T) {
		c := newClient(func(*http.Request) (*http.Response, error) {
			return sseHTTPResponse(http.StatusOK, "req-bad-json",
				"event: response.output_text.delta\ndata: {not valid json}\n\n",
			), nil
		})
		_, err := c.Stream(context.Background(), core.ModelRequest{
			Model:    core.ModelConfig{ModelID: "gpt-5"},
			Messages: []core.Message{{Role: "user", Content: "hi"}},
		}, nil)
		if !errors.Is(err, core.ErrProtocol) || !strings.Contains(err.Error(), "invalid sse json") {
			t.Fatalf("expected ErrProtocol with invalid sse json reason, got %v", err)
		}
	})

	t.Run("http_400_preserves_sanitized_truncated_summary", func(t *testing.T) {
		longTail := strings.Repeat("x", 400)
		c := newClient(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     make(http.Header),
				Body: io.NopCloser(bytes.NewBufferString(
					`{"error":{"type":"invalid_request_error","code":"invalid_value","param":"reasoning.summary","message":"bad key Bearer secret-token-123 sk-supersecretkey999 ` + longTail + `"}}`,
				)),
			}, nil
		})
		_, err := c.Stream(context.Background(), core.ModelRequest{
			Model:    core.ModelConfig{ModelID: "gpt-5"},
			Messages: []core.Message{{Role: "user", Content: "hi"}},
		}, nil)
		var mf *core.ModelFailure
		if !errors.As(err, &mf) || mf.Retryable || mf.Status != http.StatusBadRequest || mf.Code != "model_http_400" {
			t.Fatalf("expected non-retryable 400 ModelFailure, got %v", err)
		}
		if !strings.Contains(mf.Detail, "invalid_request_error") || !strings.Contains(mf.Detail, "param=reasoning.summary") {
			t.Fatalf("expected structured error tags in detail, got %q", mf.Detail)
		}
		if strings.Contains(mf.Detail, "secret-token-123") || strings.Contains(mf.Detail, "sk-supersecretkey999") {
			t.Fatalf("expected secrets redacted from error detail, got %q", mf.Detail)
		}
		if !strings.HasSuffix(mf.Detail, "…") || len(mf.Detail) > maxErrorSummaryBytes+len("…") {
			t.Fatalf("expected truncated error detail, got len=%d %q", len(mf.Detail), mf.Detail)
		}
		if !strings.Contains(err.Error(), "http 400") || !strings.Contains(err.Error(), "param=reasoning.summary") {
			t.Fatalf("expected status and summary in err.Error(), got %q", err.Error())
		}
	})

	t.Run("stream_failed_preserves_error_detail", func(t *testing.T) {
		c := newClient(func(*http.Request) (*http.Response, error) {
			return sseHTTPResponse(http.StatusOK, "req-stream-fail",
				"event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"r_fail\",\"status\":\"failed\",\"error\":{\"code\":\"unsupported_parameter\",\"message\":\"reasoning.summary is not supported\"}}}\n\n",
			), nil
		})
		_, err := c.Stream(context.Background(), core.ModelRequest{
			Model:    core.ModelConfig{ModelID: "gpt-5"},
			Messages: []core.Message{{Role: "user", Content: "hi"}},
		}, nil)
		var mf *core.ModelFailure
		if !errors.As(err, &mf) || mf.Retryable || !strings.Contains(mf.Detail, "unsupported_parameter") || !strings.Contains(mf.Detail, "reasoning.summary is not supported") {
			t.Fatalf("expected ModelFailure with stream error detail, got %v", err)
		}
	})

	t.Run("compatibility_knobs_disable_encrypted_reasoning_and_summary", func(t *testing.T) {
		captureBody := func(disableEnc bool, summary string) map[string]any {
			t.Helper()
			var got map[string]any
			c := &ResponsesClient{
				DisableEncryptedReasoning: disableEnc,
				ReasoningSummary:          summary,
				Credentials: func(context.Context) (string, string, error) {
					return "k", "https://api.example.test/v1", nil
				},
				Base: responsesRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					raw, _ := io.ReadAll(r.Body)
					_ = json.Unmarshal(raw, &got)
					return sseHTTPResponse(http.StatusOK, "req-compat",
						"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}]}}\n\n",
					), nil
				}),
			}
			_, err := c.Stream(context.Background(), core.ModelRequest{
				Model:    core.ModelConfig{ModelID: "gpt-5", ReasoningEffort: "high"},
				Messages: []core.Message{{Role: "user", Content: "hi"}},
			}, nil)
			if err != nil {
				t.Fatalf("Stream failed: %v", err)
			}
			return got
		}

		// Default behavior unchanged: include reasoning.encrypted_content + reasoning.summary="auto".
		defBody := captureBody(false, "")
		if _, hasInclude := defBody["include"]; !hasInclude {
			t.Fatalf("expected include by default, got %+v", defBody)
		}
		if r, _ := defBody["reasoning"].(map[string]any); r["effort"] != "high" || r["summary"] != "auto" {
			t.Fatalf("expected default reasoning summary=auto, got %+v", defBody["reasoning"])
		}

		// Disabled encrypted reasoning + summary="none": omit both include and reasoning.summary.
		compatBody := captureBody(true, "none")
		if _, hasInclude := compatBody["include"]; hasInclude {
			t.Fatalf("expected include omitted when DisableEncryptedReasoning=true, got %+v", compatBody)
		}
		if r, _ := compatBody["reasoning"].(map[string]any); r["effort"] != "high" || r["summary"] != nil {
			t.Fatalf("expected reasoning.summary omitted when ReasoningSummary=none, got %+v", compatBody["reasoning"])
		}

		// Explicit concise summary.
		conciseBody := captureBody(false, "concise")
		if r, _ := conciseBody["reasoning"].(map[string]any); r["summary"] != "concise" {
			t.Fatalf("expected reasoning.summary=concise, got %+v", conciseBody["reasoning"])
		}
	})

	t.Run("stream_failed_context_overflow", func(t *testing.T) {
		c := newClient(func(*http.Request) (*http.Response, error) {
			return sseHTTPResponse(http.StatusOK, "req-ovf",
				"event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"r_fail\",\"status\":\"failed\",\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"input is too long\"}}}\n\n",
			), nil
		})
		_, err := c.Stream(context.Background(), core.ModelRequest{
			Model:    core.ModelConfig{ModelID: "gpt-5"},
			Messages: []core.Message{{Role: "user", Content: "hi"}},
		}, nil)
		if !errors.Is(err, core.ErrOverflow) {
			t.Fatalf("expected ErrOverflow on context_length_exceeded, got %v", err)
		}
	})

	t.Run("http_429_is_retryable", func(t *testing.T) {
		c := newClient(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewBufferString(`{"error":{"code":"rate_limit_exceeded"}}`)),
			}, nil
		})
		_, err := c.Stream(context.Background(), core.ModelRequest{
			Model:    core.ModelConfig{ModelID: "gpt-5"},
			Messages: []core.Message{{Role: "user", Content: "hi"}},
		}, nil)
		var mf *core.ModelFailure
		if !errors.As(err, &mf) || !mf.Retryable || mf.Status != http.StatusTooManyRequests {
			t.Fatalf("expected retryable 429 ModelFailure, got %v", err)
		}
	})

	t.Run("endpoint_avoids_duplicate_responses_suffix", func(t *testing.T) {
		if got := responsesEndpoint("https://api.openai.com/v1"); got != "https://api.openai.com/v1/responses" {
			t.Fatalf("unexpected endpoint %q", got)
		}
		if got := responsesEndpoint("https://api.openai.com/v1/responses/"); got != "https://api.openai.com/v1/responses" {
			t.Fatalf("unexpected deduped endpoint %q", got)
		}
	})
}

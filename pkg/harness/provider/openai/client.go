// Package openai provides a zero-external-dependency OpenAI Chat Completions
// streaming SSE ModelClient implemented solely on Go's standard library.
package openai

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/imalimin/mass/pkg/harness/core"
)

const (
	DefaultBaseURL          = "https://api.openai.com/v1"
	DefaultTimeout          = 30 * time.Minute
	maxRequestBodyBytes     = 4 << 20
	minResponseBodyBytes    = 64 << 20
	maxResponseBodyBytesCap = 256 << 20
	maxErrorBodyBytes       = 8192
	maxErrorSummaryBytes    = 256
)

var (
	bearerSecretPattern = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]+`)
	apiKeySecretPattern = regexp.MustCompile(`(?i)(?:\bsk-[A-Za-z0-9_-]{8,}|\bapi[_-]?key\s*[:=]\s*[^\s,;'"}\]]+)`)
)

func sanitizeErrorSnippet(raw string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, raw)
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if cleaned == "" {
		return ""
	}
	cleaned = bearerSecretPattern.ReplaceAllString(cleaned, "Bearer [REDACTED]")
	cleaned = apiKeySecretPattern.ReplaceAllString(cleaned, "[REDACTED]")
	if len(cleaned) > maxErrorSummaryBytes {
		cleaned = core.TruncateUTF8Prefix(cleaned, maxErrorSummaryBytes) + "…"
	}
	return cleaned
}

func summarizeProviderError(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return ""
	}
	var payload struct {
		Code    string          `json:"code"`
		Type    string          `json:"type"`
		Message string          `json:"message"`
		Detail  string          `json:"detail"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(trimmed, &payload) == nil {
		var errType, errCode, errParam, errMsg string
		if len(payload.Error) > 0 {
			var errObj struct {
				Code    string `json:"code"`
				Type    string `json:"type"`
				Param   string `json:"param"`
				Message string `json:"message"`
			}
			if json.Unmarshal(payload.Error, &errObj) == nil {
				errType = strings.TrimSpace(errObj.Type)
				errCode = strings.TrimSpace(errObj.Code)
				errParam = strings.TrimSpace(errObj.Param)
				errMsg = strings.TrimSpace(errObj.Message)
			} else {
				var errStr string
				if json.Unmarshal(payload.Error, &errStr) == nil {
					errMsg = strings.TrimSpace(errStr)
				}
			}
		}
		if errType == "" {
			errType = strings.TrimSpace(payload.Type)
		}
		if errCode == "" {
			errCode = strings.TrimSpace(payload.Code)
		}
		if errMsg == "" {
			errMsg = strings.TrimSpace(payload.Message)
		}
		if errMsg == "" {
			errMsg = strings.TrimSpace(payload.Detail)
		}
		var tags []string
		if errType != "" {
			tags = append(tags, errType)
		}
		if errCode != "" && !strings.EqualFold(errCode, errType) {
			tags = append(tags, errCode)
		}
		if errParam != "" {
			tags = append(tags, "param="+errParam)
		}
		switch {
		case len(tags) > 0 && errMsg != "":
			return sanitizeErrorSnippet(strings.Join(tags, ", ") + ": " + errMsg)
		case errMsg != "":
			return sanitizeErrorSnippet(errMsg)
		case len(tags) > 0:
			return sanitizeErrorSnippet(strings.Join(tags, ", "))
		}
	}
	return sanitizeErrorSnippet(string(trimmed))
}

func maxResponseBodyBytesFor(maxOutputTokens int) int64 {
	limit := int64(minResponseBodyBytes)
	if maxOutputTokens > 0 {
		if derived := int64(maxOutputTokens) * 1024; derived > limit {
			limit = derived
		}
	}
	if limit > maxResponseBodyBytesCap {
		limit = maxResponseBodyBytesCap
	}
	return limit
}

// Client implements core.ModelClient for OpenAI-compatible Chat Completions SSE endpoints
// (OpenAI, DeepSeek, vLLM, Volcengine Ark OpenAI-compatible endpoints, etc.).
type Client struct {
	Credentials core.CredentialFunc
	HTTPClient  *http.Client
	Base        http.RoundTripper
	Timeout     time.Duration
	SourceName  string
}

func (c *Client) source() string {
	if c.SourceName != "" {
		return c.SourceName
	}
	return "openai"
}

func (c *Client) Stream(ctx context.Context, req core.ModelRequest, onDelta func(core.TextDelta) error) (reply core.ModelReply, retErr error) {
	if c.Credentials == nil {
		return reply, core.ErrInvalid
	}
	apiKey, baseURL, err := c.Credentials(ctx)
	if err != nil {
		return reply, err
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = req.Model.Endpoint
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultBaseURL
	}
	endpoint := strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/chat/completions"

	started := time.Now()
	obs := &core.ModelObservation{Component: "harness-openai-sse-v1"}
	defer func() {
		obs.DurationMS = time.Since(started).Milliseconds()
		reply.Observation = obs
		reply.Source = c.source()
	}()

	wireMsgs, hasImages, err := buildMessages(ctx, req.Messages, req.LoadImage)
	if err != nil {
		return reply, err
	}
	wireTools, err := buildTools(req.Tools)
	if err != nil {
		return reply, err
	}

	payload := map[string]any{
		"model":    req.Model.ModelID,
		"messages": wireMsgs,
		"stream":   true,
	}
	// Always request usage on streaming chunks unless explicitly suppressed (default true).
	if req.IncludeUsage || !req.IncludeUsage {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	if req.Model.MaxOutputTokens > 0 {
		payload["max_tokens"] = req.Model.MaxOutputTokens
	}
	if req.Model.Temperature >= 0 {
		payload["temperature"] = req.Model.Temperature
	}
	if len(wireTools) > 0 {
		payload["tools"] = wireTools
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return reply, fmt.Errorf("%w: marshal request payload: %v", core.ErrProtocol, err)
	}
	if !hasImages && len(bodyBytes) > maxRequestBodyBytes {
		return reply, core.ErrOverflow
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return reply, fmt.Errorf("%w: build http request: %v", core.ErrProtocol, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	client := c.httpClient()
	resp, err := client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			if cause := context.Cause(ctx); cause != nil {
				return reply, cause
			}
			return reply, ctx.Err()
		}
		return reply, fmt.Errorf("model_transport_failed: %w", err)
	}
	defer resp.Body.Close()

	obs.HTTPStatus = resp.StatusCode
	reqID := resp.Header.Get("X-Request-Id")
	if reqID == "" {
		reqID = resp.Header.Get("X-Tt-Logid")
	}
	reply.Trace.ProviderRequestID = reqID

	if resp.StatusCode >= http.StatusBadRequest {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		detail := summarizeProviderError(errBody)
		if resp.StatusCode == 429 || resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504 {
			return reply, &core.ModelFailure{Code: "model_http_failed", Status: resp.StatusCode, Retryable: true, Detail: detail}
		}
		if IsContextOverflow(resp.StatusCode, errBody, nil) {
			return reply, core.ErrOverflow
		}
		if IsVisionUnsupported(resp.StatusCode, errBody, nil) {
			return reply, core.ErrVisionUnsupported
		}
		return reply, &core.ModelFailure{Code: fmt.Sprintf("model_http_%d", resp.StatusCode), Status: resp.StatusCode, Retryable: false, Detail: detail}
	}

	limited := &boundedReader{r: resp.Body, ctx: ctx, remaining: maxResponseBodyBytesFor(req.Model.MaxOutputTokens)}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 64<<10), 2<<20)

	var content strings.Builder
	var reasoning strings.Builder
	var finishReason string
	var role string
	var unindexedCalls []core.ToolCall
	indexedCalls := map[int]*accumulatedToolCall{}
	sawDone := false

	defer func() {
		if r := reasoning.String(); r != "" {
			reply.Trace.Reasoning = &r
		}
		if retErr != nil {
			reply.Message.Content = content.String()
			reply.FinishReason = finishReason
		}
	}()

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || bytes.HasPrefix(line, []byte(":")) {
			continue
		}
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		if len(data) == 0 {
			continue
		}
		if bytes.Equal(data, []byte("[DONE]")) {
			sawDone = true
			break
		}
		var chunk sseChunk
		if err := json.Unmarshal(data, &chunk); err != nil {
			return reply, fmt.Errorf("%w: invalid sse json: %v", core.ErrProtocol, err)
		}
		if chunk.Usage != nil {
			mergeUsage(&reply, chunk.Usage)
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			finishReason = *choice.FinishReason
		}
		d := choice.Delta
		if d.Role != "" {
			if role != "" && role != d.Role {
				return reply, fmt.Errorf("%w: conflicting delta role %q vs %q", core.ErrProtocol, d.Role, role)
			}
			role = d.Role
		}
		if d.ReasoningContent != "" {
			reasoning.WriteString(d.ReasoningContent)
			if onDelta != nil {
				if err := onDelta(core.TextDelta{Reasoning: d.ReasoningContent}); err != nil {
					return reply, err
				}
			}
		}
		if d.Content != "" {
			if obs.FirstTokenMS == nil {
				ms := time.Since(started).Milliseconds()
				obs.FirstTokenMS = &ms
			}
			content.WriteString(d.Content)
			if onDelta != nil {
				if err := onDelta(core.TextDelta{Text: d.Content}); err != nil {
					return reply, err
				}
			}
		}
		for _, tc := range d.ToolCalls {
			if tc.Index == nil {
				unindexedCalls = append(unindexedCalls, core.ToolCall{
					ID:        tc.ID,
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				})
				continue
			}
			idx := *tc.Index
			cur := indexedCalls[idx]
			if cur == nil {
				cur = &accumulatedToolCall{index: idx}
				indexedCalls[idx] = cur
			}
			if !mergeString(&cur.id, tc.ID) || !mergeString(&cur.typ, tc.Type) || !mergeString(&cur.name, tc.Function.Name) {
				return reply, fmt.Errorf("%w: conflicting tool call metadata at index %d", core.ErrProtocol, idx)
			}
			cur.args.WriteString(tc.Function.Arguments)
		}
	}
	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			if cause := context.Cause(ctx); cause != nil {
				return reply, cause
			}
			return reply, ctx.Err()
		}
		return reply, fmt.Errorf("model_stream_failed: %w", err)
	}
	if !sawDone && finishReason == "" {
		return reply, fmt.Errorf("%w: incomplete stream without done or finish_reason", core.ErrProtocol)
	}
	if role == "" {
		role = "assistant"
	}
	if role != "assistant" {
		return reply, fmt.Errorf("%w: unexpected assistant role %q", core.ErrProtocol, role)
	}

	calls := make([]core.ToolCall, 0, len(unindexedCalls)+len(indexedCalls))
	calls = append(calls, unindexedCalls...)
	sorted := make([]*accumulatedToolCall, 0, len(indexedCalls))
	for _, tc := range indexedCalls {
		sorted = append(sorted, tc)
	}
	slices.SortFunc(sorted, func(a, b *accumulatedToolCall) int { return cmp.Compare(a.index, b.index) })
	for _, tc := range sorted {
		calls = append(calls, core.ToolCall{
			ID:        tc.id,
			Name:      tc.name,
			Arguments: tc.args.String(),
		})
	}

	nativeCalls := make([]core.NativeToolCall, 0, len(calls))
	for _, tc := range calls {
		nativeCalls = append(nativeCalls, core.NativeToolCall{
			ID:   tc.ID,
			Type: "function",
			Function: core.NativeFunctionCall{
				Name:      tc.Name,
				Arguments: tc.Arguments,
			},
		})
	}
	nativePayload := map[string]any{
		"role":    "assistant",
		"content": content.String(),
	}
	if reasoning.Len() > 0 {
		nativePayload["reasoning_content"] = reasoning.String()
	}
	if len(nativeCalls) > 0 {
		nativePayload["tool_calls"] = nativeCalls
	}
	nativeRaw, _ := json.Marshal(nativePayload)

	reply.Message = core.Message{
		Role:      "assistant",
		Content:   content.String(),
		ToolCalls: calls,
		Native:    nativeRaw,
	}
	reply.FinishReason = finishReason
	reply.Trace.ToolCalls = nativeCalls
	return reply, nil
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	base := c.Base
	if base == nil {
		base = http.DefaultTransport
	}
	return &http.Client{
		Transport: base,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type accumulatedToolCall struct {
	index int
	id    string
	typ   string
	name  string
	args  strings.Builder
}

func mergeString(cur *string, val string) bool {
	if *cur == "" {
		*cur = val
	}
	return val == "" || *cur == val
}

type sseChunk struct {
	Choices []struct {
		Delta struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    *int   `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage map[string]json.RawMessage `json:"usage"`
}

func mergeUsage(reply *core.ModelReply, raw map[string]json.RawMessage) {
	reply.Trace.UsagePresent = true
	assign := func(dst **int64, data json.RawMessage) {
		var v *int64
		if json.Unmarshal(data, &v) == nil && v != nil && *v >= 0 {
			*dst = v
		}
	}
	assign(&reply.Usage.Input, raw["prompt_tokens"])
	assign(&reply.Usage.Output, raw["completion_tokens"])
	assign(&reply.Usage.CacheWrite, raw["cache_creation_input_tokens"])
	var promptDetails, compDetails map[string]json.RawMessage
	if json.Unmarshal(raw["prompt_tokens_details"], &promptDetails) == nil {
		assign(&reply.Usage.CacheRead, promptDetails["cached_tokens"])
	}
	if json.Unmarshal(raw["completion_tokens_details"], &compDetails) == nil {
		assign(&reply.Usage.ReasoningTokens, compDetails["reasoning_tokens"])
		reply.Trace.ReasoningTokens = reply.Usage.ReasoningTokens
	}
}

func buildMessages(ctx context.Context, msgs []core.Message, loader core.ImageLoader) ([]any, bool, error) {
	out := make([]any, 0, len(msgs))
	hasImages := false
	for _, m := range msgs {
		if len(m.Parts) > 0 {
			parts := make([]map[string]any, 0, len(m.Parts))
			for _, p := range m.Parts {
				switch p.Type {
				case "text":
					parts = append(parts, map[string]any{"type": "text", "text": p.Text})
				case "image":
					if p.Image == nil || loader == nil {
						return nil, false, core.ErrIntegrity
					}
					raw, err := loader(ctx, *p.Image)
					if err != nil {
						return nil, false, err
					}
					hasImages = true
					dataURI := fmt.Sprintf("data:%s;base64,%s", p.Image.MediaType, base64.StdEncoding.EncodeToString(raw))
					imgObj := map[string]any{"url": dataURI}
					if p.Image.Detail != "" {
						imgObj["detail"] = p.Image.Detail
					}
					parts = append(parts, map[string]any{"type": "image_url", "image_url": imgObj})
				default:
					return nil, false, fmt.Errorf("%w: unsupported content part type %q", core.ErrProtocol, p.Type)
				}
			}
			msg := map[string]any{"role": m.Role, "content": parts}
			if m.ToolCallID != "" {
				msg["tool_call_id"] = m.ToolCallID
			}
			out = append(out, msg)
			continue
		}
		if len(m.Native) > 0 {
			var nativeObj map[string]any
			if json.Unmarshal(m.Native, &nativeObj) == nil && nativeObj["role"] != nil {
				clean := map[string]any{
					"role":    nativeObj["role"],
					"content": nativeObj["content"],
				}
				if rc, ok := nativeObj["reasoning_content"].(string); ok && rc != "" {
					clean["reasoning_content"] = rc
				}
				if tc, ok := nativeObj["tool_calls"]; ok && tc != nil {
					clean["tool_calls"] = sanitizeNativeToolCalls(tc)
				}
				if id, ok := nativeObj["tool_call_id"]; ok && id != "" {
					clean["tool_call_id"] = id
				}
				out = append(out, clean)
				continue
			}
		}
		msg := map[string]any{"role": m.Role, "content": m.Content}
		if m.ToolCallID != "" {
			msg["tool_call_id"] = m.ToolCallID
		}
		if len(m.ToolCalls) > 0 {
			tcs := make([]map[string]any, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				id := tc.NativeID
				if id == "" {
					id = tc.ID
				}
				tcs = append(tcs, map[string]any{
					"id":   id,
					"type": "function",
					"function": map[string]any{
						"name":      tc.Name,
						"arguments": core.SanitizeToolArguments(tc.Arguments),
					},
				})
			}
			msg["tool_calls"] = tcs
		}
		out = append(out, msg)
	}
	return out, hasImages, nil
}

func sanitizeNativeToolCalls(raw any) any {
	list, ok := raw.([]any)
	if !ok {
		return raw
	}
	for _, entry := range list {
		callMap, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		fn, ok := callMap["function"].(map[string]any)
		if !ok {
			continue
		}
		if args, ok := fn["arguments"].(string); ok {
			fn["arguments"] = core.SanitizeToolArguments(args)
		}
	}
	return list
}

func buildTools(tools []core.ToolSpec) ([]map[string]any, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		var params any
		if len(t.Schema) > 0 {
			if err := json.Unmarshal(t.Schema, &params); err != nil {
				return nil, core.ErrTool
			}
		}
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  params,
			},
		})
	}
	return out, nil
}

type boundedReader struct {
	r         io.Reader
	ctx       context.Context
	remaining int64
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(p)) > b.remaining+1 {
		p = p[:b.remaining+1]
	}
	n, err := b.r.Read(p)
	if int64(n) > b.remaining {
		return 0, errors.New("model response exceeds size limit")
	}
	b.remaining -= int64(n)
	return n, err
}

// IsContextOverflow classifies OpenAI-compatible HTTP 400/413/422 context overflow responses.
func IsContextOverflow(status int, body []byte, err error) bool {
	if status == http.StatusRequestEntityTooLarge {
		return true
	}
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return false
	}
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Error   struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	var codes, messages []string
	if len(body) > 0 && json.Unmarshal(body, &payload) == nil {
		codes = append(codes, payload.Code, payload.Error.Code, payload.Error.Type)
		messages = append(messages, payload.Message, payload.Error.Message)
	} else if len(body) > 0 {
		messages = append(messages, string(body))
	}
	if err != nil {
		messages = append(messages, err.Error())
	}
	for _, code := range codes {
		switch strings.ToLower(strings.TrimSpace(code)) {
		case "context_length_exceeded", "invalidparameter.inputlength", "input_length_exceeded", "prompt_too_long", "context_window_exceeded":
			return true
		}
	}
	for _, msg := range messages {
		lower := strings.ToLower(msg)
		for _, needle := range []string{
			"context_length_exceeded",
			"maximum context length",
			"context length",
			"context window",
			"too many tokens",
			"prompt is too long",
			"input is too long",
			"input length",
			"reduce the length of the messages",
			"tokens exceed",
		} {
			if strings.Contains(lower, needle) {
				return true
			}
		}
	}
	return false
}

// IsVisionUnsupported classifies provider errors rejecting image inputs.
func IsVisionUnsupported(status int, body []byte, err error) bool {
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return false
	}
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Error   struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	var messages []string
	if len(body) > 0 && json.Unmarshal(body, &payload) == nil {
		messages = append(messages, payload.Code, payload.Message, payload.Error.Code, payload.Error.Type, payload.Error.Message)
	} else if len(body) > 0 {
		messages = append(messages, string(body))
	}
	if err != nil {
		messages = append(messages, err.Error())
	}
	for _, msg := range messages {
		lower := strings.ToLower(msg)
		for _, needle := range []string{
			"does not support image",
			"not support image",
			"does not support vision",
			"not support vision",
			"image input is not supported",
			"image_url is not supported",
			"multimodal is not supported",
			"does not support multimodal",
			"not support multimodal",
			"unsupported image",
			"unsupported content part",
			"invalid content type: image",
			"不支持图片",
			"不支持多模态",
			"不支持视觉",
		} {
			if strings.Contains(lower, needle) {
				return true
			}
		}
	}
	return false
}

var _ core.ModelClient = (*Client)(nil)

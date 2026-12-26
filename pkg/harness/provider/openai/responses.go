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
	"slices"
	"strings"
	"time"

	"github.com/imalimin/mass/pkg/harness/core"
)

const (
	ProviderResponses        = "openai-responses"
	maxResponsesSSELineBytes = 4 << 20
)

// ResponsesClient implements core.ModelClient for the OpenAI Responses API
// (/v1/responses) in stateless mode (store: false, full input[] per step).
type ResponsesClient struct {
	Credentials               core.CredentialFunc
	HTTPClient                *http.Client
	Base                      http.RoundTripper
	Timeout                   time.Duration
	SourceName                string
	DisableEncryptedReasoning bool
	// ReasoningSummary controls reasoning.summary when ReasoningEffort is set.
	// Empty defaults to "auto"; "none" or "off" omits the summary field.
	ReasoningSummary string
}

func (c *ResponsesClient) effectiveReasoningSummary() string {
	switch s := strings.ToLower(strings.TrimSpace(c.ReasoningSummary)); s {
	case "":
		return "auto"
	case "none", "off":
		return ""
	default:
		return s
	}
}

func (c *ResponsesClient) source() string {
	if c.SourceName != "" {
		return c.SourceName
	}
	return ProviderResponses
}

// Source returns the normalized provider source identifier.
func (c *ResponsesClient) Source() string {
	return c.source()
}

func (c *ResponsesClient) httpClient() *http.Client {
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

func responsesEndpoint(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(trimmed, "/responses") {
		return trimmed
	}
	return trimmed + "/responses"
}

type responsesNativeEnvelope struct {
	Protocol string            `json:"protocol"`
	Items    []json.RawMessage `json:"items"`
}

func (c *ResponsesClient) Stream(ctx context.Context, req core.ModelRequest, onDelta func(core.TextDelta) error) (reply core.ModelReply, retErr error) {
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
	endpoint := responsesEndpoint(baseURL)

	started := time.Now()
	obs := &core.ModelObservation{Component: "harness-openai-responses-sse-v1"}
	defer func() {
		obs.DurationMS = time.Since(started).Milliseconds()
		reply.Observation = obs
		reply.Source = c.source()
	}()

	instructions, wireInput, hasImages, err := buildResponsesInput(ctx, req.Messages, req.LoadImage)
	if err != nil {
		return reply, err
	}
	wireTools, err := buildResponsesTools(req.Tools)
	if err != nil {
		return reply, err
	}

	payload := map[string]any{
		"model":  req.Model.ModelID,
		"input":  wireInput,
		"stream": true,
		"store":  false,
	}
	if instructions != "" {
		payload["instructions"] = instructions
	}
	if req.Model.MaxOutputTokens > 0 {
		payload["max_output_tokens"] = req.Model.MaxOutputTokens
	}
	if effort := strings.TrimSpace(req.Model.ReasoningEffort); effort != "" {
		reasoningCfg := map[string]any{
			"effort": effort,
		}
		if summary := c.effectiveReasoningSummary(); summary != "" {
			reasoningCfg["summary"] = summary
		}
		payload["reasoning"] = reasoningCfg
	} else if req.Model.Temperature >= 0 {
		payload["temperature"] = req.Model.Temperature
	}
	if !c.DisableEncryptedReasoning {
		payload["include"] = []string{"reasoning.encrypted_content"}
	}
	if len(wireTools) > 0 {
		payload["tools"] = wireTools
	}
	if key := strings.TrimSpace(req.CacheKey); key != "" {
		payload["prompt_cache_key"] = key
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

	resp, err := c.httpClient().Do(httpReq)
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

	limit := maxResponseBodyBytesFor(req.Model.MaxOutputTokens)
	reader := &boundedReader{r: resp.Body, ctx: ctx, remaining: limit}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), maxResponsesSSELineBytes)

	var (
		content          strings.Builder
		reasoning        strings.Builder
		finishReason     string
		firstToken       bool
		terminalReceived bool
		eventName        string
		items            = map[int]*responsesOutputItem{}
	)

	emitText := func(delta string) error {
		if delta == "" {
			return nil
		}
		if !firstToken {
			firstToken = true
			ms := time.Since(started).Milliseconds()
			obs.FirstTokenMS = &ms
		}
		content.WriteString(delta)
		if onDelta != nil {
			return onDelta(core.TextDelta{Text: delta})
		}
		return nil
	}

	emitReasoning := func(delta string) error {
		if delta == "" {
			return nil
		}
		if !firstToken {
			firstToken = true
			ms := time.Since(started).Milliseconds()
			obs.FirstTokenMS = &ms
		}
		reasoning.WriteString(delta)
		if onDelta != nil {
			return onDelta(core.TextDelta{Reasoning: delta})
		}
		return nil
	}

	getItem := func(idx int) *responsesOutputItem {
		it, ok := items[idx]
		if !ok {
			it = &responsesOutputItem{outputIndex: idx}
			items[idx] = it
		}
		return it
	}

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return reply, cause
			}
			return reply, err
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			eventName = ""
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}

		var ev responsesSSEEvent
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return reply, fmt.Errorf("%w: invalid sse json: %v", core.ErrProtocol, err)
		}
		evType := ev.Type
		if evType == "" {
			evType = eventName
		}

		switch evType {
		case "response.created", "response.in_progress":
			if ev.Response != nil && reply.Trace.ProviderRequestID == "" && ev.Response.ID != "" {
				reply.Trace.ProviderRequestID = ev.Response.ID
			}

		case "response.output_item.added":
			if ev.Item != nil {
				it := getItem(ev.OutputIndex)
				it.applyMeta(*ev.Item)
			}

		case "response.output_text.delta":
			if err := emitText(ev.Delta); err != nil {
				return reply, err
			}
			it := getItem(ev.OutputIndex)
			if it.typ == "" {
				it.typ = "message"
			}
			it.text.WriteString(ev.Delta)

		case "response.output_text.done":
			it := getItem(ev.OutputIndex)
			if it.typ == "" {
				it.typ = "message"
			}
			if it.text.Len() == 0 && ev.Text != "" {
				if err := emitText(ev.Text); err != nil {
					return reply, err
				}
				it.text.WriteString(ev.Text)
			}

		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if err := emitReasoning(ev.Delta); err != nil {
				return reply, err
			}

		case "response.function_call_arguments.delta":
			it := getItem(ev.OutputIndex)
			if it.typ == "" {
				it.typ = "function_call"
			}
			it.args.WriteString(ev.Delta)

		case "response.function_call_arguments.done":
			it := getItem(ev.OutputIndex)
			if it.typ == "" {
				it.typ = "function_call"
			}
			if ev.Arguments != "" {
				it.args.Reset()
				it.args.WriteString(ev.Arguments)
			}
			if ev.Name != "" && it.name == "" {
				it.name = ev.Name
			}

		case "response.output_item.done":
			if ev.Item != nil {
				it := getItem(ev.OutputIndex)
				it.applyDone(*ev.Item)
				if it.typ == "message" && it.text.Len() == 0 {
					if full := extractResponsesMessageText(ev.Item.Content); full != "" {
						if err := emitText(full); err != nil {
							return reply, err
						}
						it.text.WriteString(full)
					}
				}
				if it.typ == "reasoning" && reasoning.Len() == 0 {
					if sumText := extractResponsesReasoningSummary(ev.Item.Summary); sumText != "" {
						if err := emitReasoning(sumText); err != nil {
							return reply, err
						}
					}
				}
			}

		case "response.completed", "response.incomplete":
			terminalReceived = true
			if ev.Response != nil {
				if reply.Trace.ProviderRequestID == "" && ev.Response.ID != "" {
					reply.Trace.ProviderRequestID = ev.Response.ID
				}
				if len(ev.Response.Usage) > 0 {
					mergeResponsesUsage(&reply, ev.Response.Usage)
				}
				for idx, rawItem := range ev.Response.Output {
					it := getItem(idx)
					if !it.done {
						it.applyDone(rawItem)
						if it.typ == "message" && it.text.Len() == 0 {
							if full := extractResponsesMessageText(rawItem.Content); full != "" {
								if err := emitText(full); err != nil {
									return reply, err
								}
								it.text.WriteString(full)
							}
						}
						if it.typ == "reasoning" && reasoning.Len() == 0 {
							if sumText := extractResponsesReasoningSummary(rawItem.Summary); sumText != "" {
								if err := emitReasoning(sumText); err != nil {
									return reply, err
								}
							}
						}
					}
				}
				if evType == "response.incomplete" || ev.Response.Status == "incomplete" {
					reason := ""
					if ev.Response.IncompleteDetails != nil {
						reason = strings.TrimSpace(ev.Response.IncompleteDetails.Reason)
					}
					switch reason {
					case "max_output_tokens":
						finishReason = "length"
					case "content_filter":
						finishReason = "content_filter"
					case "":
						finishReason = "length"
					default:
						finishReason = reason
					}
				}
			}

		case "response.failed":
			terminalReceived = true
			var code, msg string
			if ev.Response != nil && ev.Response.Error != nil {
				code, msg = ev.Response.Error.Code, ev.Response.Error.Message
			}
			return reply, classifyResponsesStreamError(code, msg)

		case "error":
			terminalReceived = true
			var code, msg string
			if ev.Error != nil {
				code, msg = ev.Error.Code, ev.Error.Message
			} else {
				code, msg = ev.Code, ev.Message
			}
			return reply, classifyResponsesStreamError(code, msg)
		}
	}

	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			if cause := context.Cause(ctx); cause != nil {
				return reply, cause
			}
			return reply, ctx.Err()
		}
		if errors.Is(err, bufio.ErrTooLong) {
			return reply, fmt.Errorf("%w: sse line exceeds max buffer (%d bytes)", core.ErrProtocol, maxResponsesSSELineBytes)
		}
		return reply, fmt.Errorf("model_stream_read_failed: %w", err)
	}
	if !terminalReceived {
		return reply, fmt.Errorf("%w: missing terminal response event", core.ErrProtocol)
	}

	ordered := make([]*responsesOutputItem, 0, len(items))
	for _, it := range items {
		ordered = append(ordered, it)
	}
	slices.SortFunc(ordered, func(a, b *responsesOutputItem) int {
		return cmp.Compare(a.outputIndex, b.outputIndex)
	})

	calls := make([]core.ToolCall, 0)
	nativeCalls := make([]core.NativeToolCall, 0)
	nativeItems := make([]json.RawMessage, 0, len(ordered))

	for _, it := range ordered {
		switch it.typ {
		case "function_call":
			callID := it.callID
			if callID == "" {
				callID = it.id
			}
			args := it.args.String()
			calls = append(calls, core.ToolCall{
				ID:        callID,
				NativeID:  callID,
				Name:      it.name,
				Arguments: args,
			})
			nativeCalls = append(nativeCalls, core.NativeToolCall{
				ID:   callID,
				Type: "function",
				Function: core.NativeFunctionCall{
					Name:      it.name,
					Arguments: args,
				},
			})
			if raw, err := it.toNativeItem(); err == nil && len(raw) > 0 {
				nativeItems = append(nativeItems, raw)
			}
		case "reasoning", "message":
			if raw, err := it.toNativeItem(); err == nil && len(raw) > 0 {
				nativeItems = append(nativeItems, raw)
			}
		}
	}

	if finishReason == "" {
		if len(calls) > 0 {
			finishReason = "tool_calls"
		} else {
			finishReason = "stop"
		}
	}
	if reasoning.Len() > 0 {
		rs := reasoning.String()
		reply.Trace.Reasoning = &rs
	}

	var nativeRaw json.RawMessage
	if len(nativeItems) > 0 {
		nativeRaw, _ = json.Marshal(responsesNativeEnvelope{
			Protocol: "responses",
			Items:    nativeItems,
		})
	}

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

type responsesWireItem struct {
	Type             string                `json:"type"`
	ID               string                `json:"id,omitempty"`
	Role             string                `json:"role,omitempty"`
	Status           string                `json:"status,omitempty"`
	CallID           string                `json:"call_id,omitempty"`
	Name             string                `json:"name,omitempty"`
	Arguments        string                `json:"arguments,omitempty"`
	Content          []responsesWirePart   `json:"content,omitempty"`
	Summary          []responsesSummaryRec `json:"summary,omitempty"`
	EncryptedContent string                `json:"encrypted_content,omitempty"`
}

type responsesWirePart struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type responsesSummaryRec struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type responsesStreamError struct {
	Code    string `json:"code"`
	Type    string `json:"type"`
	Message string `json:"message"`
}

type responsesPayload struct {
	ID                string                     `json:"id"`
	Status            string                     `json:"status"`
	Output            []responsesWireItem        `json:"output"`
	Usage             map[string]json.RawMessage `json:"usage"`
	Error             *responsesStreamError      `json:"error"`
	IncompleteDetails *struct{ Reason string }   `json:"incomplete_details"`
}

type responsesSSEEvent struct {
	Type        string                `json:"type"`
	OutputIndex int                   `json:"output_index"`
	Delta       string                `json:"delta"`
	Text        string                `json:"text"`
	Arguments   string                `json:"arguments"`
	Name        string                `json:"name"`
	Code        string                `json:"code"`
	Message     string                `json:"message"`
	Item        *responsesWireItem    `json:"item"`
	Response    *responsesPayload     `json:"response"`
	Error       *responsesStreamError `json:"error"`
}

type responsesOutputItem struct {
	outputIndex      int
	typ              string
	id               string
	callID           string
	name             string
	args             strings.Builder
	text             strings.Builder
	summary          []responsesSummaryRec
	encryptedContent string
	done             bool
}

func (o *responsesOutputItem) applyMeta(w responsesWireItem) {
	if w.Type != "" {
		o.typ = w.Type
	}
	if w.ID != "" {
		o.id = w.ID
	}
	if w.CallID != "" {
		o.callID = w.CallID
	}
	if w.Name != "" {
		o.name = w.Name
	}
	if w.Arguments != "" && o.args.Len() == 0 {
		o.args.WriteString(w.Arguments)
	}
	if len(w.Summary) > 0 {
		o.summary = w.Summary
	}
	if w.EncryptedContent != "" {
		o.encryptedContent = w.EncryptedContent
	}
}

func (o *responsesOutputItem) applyDone(w responsesWireItem) {
	o.applyMeta(w)
	if w.Arguments != "" {
		o.args.Reset()
		o.args.WriteString(w.Arguments)
	}
	if len(w.Summary) > 0 {
		o.summary = w.Summary
	}
	if w.EncryptedContent != "" {
		o.encryptedContent = w.EncryptedContent
	}
	o.done = true
}

func (o *responsesOutputItem) toNativeItem() (json.RawMessage, error) {
	switch o.typ {
	case "reasoning":
		item := map[string]any{
			"type": "reasoning",
		}
		if o.id != "" {
			item["id"] = o.id
		}
		if len(o.summary) > 0 {
			item["summary"] = o.summary
		} else {
			item["summary"] = []responsesSummaryRec{}
		}
		if o.encryptedContent != "" {
			item["encrypted_content"] = o.encryptedContent
		}
		return json.Marshal(item)
	case "message":
		txt := o.text.String()
		if txt == "" {
			return nil, nil
		}
		return json.Marshal(map[string]any{
			"type": "message",
			"role": "assistant",
			"content": []map[string]any{{
				"type": "output_text",
				"text": txt,
			}},
		})
	case "function_call":
		callID := o.callID
		if callID == "" {
			callID = o.id
		}
		return json.Marshal(map[string]any{
			"type":      "function_call",
			"call_id":   callID,
			"name":      o.name,
			"arguments": o.args.String(),
		})
	default:
		return nil, nil
	}
}

func extractResponsesMessageText(parts []responsesWirePart) string {
	var b strings.Builder
	for _, p := range parts {
		if (p.Type == "output_text" || p.Type == "text") && p.Text != "" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

func extractResponsesReasoningSummary(summary []responsesSummaryRec) string {
	var b strings.Builder
	for _, s := range summary {
		if s.Text != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(s.Text)
		}
	}
	return b.String()
}

func mergeResponsesUsage(reply *core.ModelReply, raw map[string]json.RawMessage) {
	reply.Trace.UsagePresent = true
	assign := func(dst **int64, data json.RawMessage) {
		var v *int64
		if json.Unmarshal(data, &v) == nil && v != nil && *v >= 0 {
			*dst = v
		}
	}
	assign(&reply.Usage.Input, raw["input_tokens"])
	assign(&reply.Usage.Output, raw["output_tokens"])
	var inputDetails, outputDetails map[string]json.RawMessage
	if json.Unmarshal(raw["input_tokens_details"], &inputDetails) == nil {
		assign(&reply.Usage.CacheRead, inputDetails["cached_tokens"])
	}
	if json.Unmarshal(raw["output_tokens_details"], &outputDetails) == nil {
		assign(&reply.Usage.ReasoningTokens, outputDetails["reasoning_tokens"])
		reply.Trace.ReasoningTokens = reply.Usage.ReasoningTokens
	}
}

func classifyResponsesStreamError(code, msg string) error {
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": msg,
		},
	})
	if IsContextOverflow(http.StatusBadRequest, body, nil) {
		return core.ErrOverflow
	}
	if IsVisionUnsupported(http.StatusBadRequest, body, nil) {
		return core.ErrVisionUnsupported
	}
	detail := summarizeProviderError(body)
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "rate_limit_exceeded", "server_error", "service_unavailable", "too_many_requests":
		return &core.ModelFailure{Code: "model_http_failed", Status: http.StatusServiceUnavailable, Retryable: true, Detail: detail}
	}
	return &core.ModelFailure{Code: "model_http_failed", Status: http.StatusBadRequest, Retryable: false, Detail: detail}
}

func buildResponsesInput(ctx context.Context, msgs []core.Message, loader core.ImageLoader) (string, []any, bool, error) {
	instructions := ""
	out := make([]any, 0, len(msgs))
	hasImages := false

	buildParts := func(parts []core.ContentPart) ([]map[string]any, error) {
		wireParts := make([]map[string]any, 0, len(parts))
		for _, p := range parts {
			switch p.Type {
			case "text":
				wireParts = append(wireParts, map[string]any{
					"type": "input_text",
					"text": p.Text,
				})
			case "image":
				if p.Image == nil || loader == nil {
					return nil, core.ErrIntegrity
				}
				raw, err := loader(ctx, *p.Image)
				if err != nil {
					return nil, err
				}
				hasImages = true
				dataURI := fmt.Sprintf("data:%s;base64,%s", p.Image.MediaType, base64.StdEncoding.EncodeToString(raw))
				imgPart := map[string]any{
					"type":      "input_image",
					"image_url": dataURI,
				}
				if p.Image.Detail != "" {
					imgPart["detail"] = p.Image.Detail
				}
				wireParts = append(wireParts, imgPart)
			default:
				return nil, fmt.Errorf("%w: unsupported content part type %q", core.ErrProtocol, p.Type)
			}
		}
		return wireParts, nil
	}

	for _, m := range msgs {
		switch m.Role {
		case "system":
			if instructions == "" && len(out) == 0 && len(m.Parts) == 0 {
				instructions = m.Content
				continue
			}
			out = append(out, map[string]any{
				"type":    "message",
				"role":    "developer",
				"content": m.Content,
			})

		case "developer":
			out = append(out, map[string]any{
				"type":    "message",
				"role":    "developer",
				"content": m.Content,
			})

		case "user":
			if len(m.Parts) > 0 {
				wireParts, err := buildParts(m.Parts)
				if err != nil {
					return "", nil, false, err
				}
				out = append(out, map[string]any{
					"type":    "message",
					"role":    "user",
					"content": wireParts,
				})
			} else {
				out = append(out, map[string]any{
					"type":    "message",
					"role":    "user",
					"content": m.Content,
				})
			}

		case "assistant":
			if len(m.Native) > 0 {
				var env responsesNativeEnvelope
				if json.Unmarshal(m.Native, &env) == nil && env.Protocol == "responses" && len(env.Items) > 0 {
					for _, item := range env.Items {
						out = append(out, sanitizeResponsesNativeItem(item))
					}
					continue
				}
			}
			if m.Content != "" {
				out = append(out, map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []map[string]any{{
						"type": "output_text",
						"text": m.Content,
					}},
				})
			}
			for _, tc := range m.ToolCalls {
				callID := tc.NativeID
				if callID == "" {
					callID = tc.ID
				}
				out = append(out, map[string]any{
					"type":      "function_call",
					"call_id":   callID,
					"name":      tc.Name,
					"arguments": core.SanitizeToolArguments(tc.Arguments),
				})
			}

		case "tool":
			if len(m.Parts) > 0 {
				wireParts, err := buildParts(m.Parts)
				if err != nil {
					return "", nil, false, err
				}
				out = append(out, map[string]any{
					"type":    "function_call_output",
					"call_id": m.ToolCallID,
					"output":  wireParts,
				})
			} else {
				out = append(out, map[string]any{
					"type":    "function_call_output",
					"call_id": m.ToolCallID,
					"output":  m.Content,
				})
			}

		default:
			out = append(out, map[string]any{
				"type":    "message",
				"role":    m.Role,
				"content": m.Content,
			})
		}
	}
	return instructions, out, hasImages, nil
}

func sanitizeResponsesNativeItem(item json.RawMessage) any {
	var obj map[string]any
	if json.Unmarshal(item, &obj) != nil {
		return item
	}
	if obj["type"] == "function_call" {
		if args, ok := obj["arguments"].(string); ok {
			sanitized := core.SanitizeToolArguments(args)
			if sanitized != args {
				obj["arguments"] = sanitized
				return obj
			}
		}
	}
	return item
}

func buildResponsesTools(tools []core.ToolSpec) ([]map[string]any, error) {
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
			"type":        "function",
			"name":        t.Name,
			"description": t.Description,
			"parameters":  params,
		})
	}
	return out, nil
}

var _ core.ModelClient = (*ResponsesClient)(nil)

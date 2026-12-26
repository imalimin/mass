// Package ark provides an optional Volcengine Ark ModelClient backed by
// eino-ext/components/model/ark, isolated as a leaf package so core pkg/harness
// packages carry zero cloud SDK dependencies.
package ark

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	einoark "github.com/cloudwego/eino-ext/components/model/ark"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	jschema "github.com/eino-contrib/jsonschema"
	"github.com/imalimin/mass/pkg/harness/core"
)

const DefaultTimeout = 30 * time.Minute

// Client implements core.ModelClient for Volcengine Ark (and optional Eino Fake models).
type Client struct {
	Credentials core.CredentialFunc
	Base        http.RoundTripper
	Fake        model.ToolCallingChatModel
	Timeout     time.Duration
}

func (c *Client) source() string {
	if c.Fake != nil {
		return "fake"
	}
	return "ark"
}

func (c *Client) Stream(ctx context.Context, req core.ModelRequest, onDelta func(core.TextDelta) error) (reply core.ModelReply, retErr error) {
	messages := make([]*schema.Message, 0, len(req.Messages))
	hasImages := false
	for _, m := range req.Messages {
		var out schema.Message
		if len(m.Native) > 0 {
			if json.Unmarshal(m.Native, &out) != nil {
				return reply, core.ErrProtocol
			}
			for i := range out.ToolCalls {
				out.ToolCalls[i].Function.Arguments = core.SanitizeToolArguments(out.ToolCalls[i].Function.Arguments)
			}
		} else if len(m.Parts) > 0 {
			out.Role = schema.RoleType(m.Role)
			out.ToolCallID = m.ToolCallID
			out.UserInputMultiContent = make([]schema.MessageInputPart, 0, len(m.Parts))
			for _, part := range m.Parts {
				switch part.Type {
				case "text":
					out.UserInputMultiContent = append(out.UserInputMultiContent, schema.MessageInputPart{
						Type: schema.ChatMessagePartTypeText,
						Text: part.Text,
					})
				case "image":
					if part.Image == nil || req.LoadImage == nil {
						return reply, core.ErrIntegrity
					}
					raw, err := req.LoadImage(ctx, *part.Image)
					if err != nil {
						return reply, err
					}
					encoded := base64.StdEncoding.EncodeToString(raw)
					hasImages = true
					out.UserInputMultiContent = append(out.UserInputMultiContent, schema.MessageInputPart{
						Type: schema.ChatMessagePartTypeImageURL,
						Image: &schema.MessageInputImage{
							MessagePartCommon: schema.MessagePartCommon{
								Base64Data: &encoded,
								MIMEType:   part.Image.MediaType,
							},
							Detail: schema.ImageURLDetail(part.Image.Detail),
						},
					})
				default:
					return reply, core.ErrProtocol
				}
			}
		} else {
			out.Role = schema.RoleType(m.Role)
			out.Content = m.Content
			out.ToolCallID = m.ToolCallID
			for _, call := range m.ToolCalls {
				id := call.NativeID
				if id == "" {
					id = call.ID
				}
				out.ToolCalls = append(out.ToolCalls, schema.ToolCall{
					ID:       id,
					Type:     "function",
					Function: schema.FunctionCall{Name: call.Name, Arguments: core.SanitizeToolArguments(call.Arguments)},
				})
			}
		}
		messages = append(messages, &out)
	}

	tools := make([]*schema.ToolInfo, 0, len(req.Tools))
	for _, t := range req.Tools {
		var schemaValue jschema.Schema
		if err := json.Unmarshal(t.Schema, &schemaValue); err != nil {
			return reply, core.ErrTool
		}
		tools = append(tools, &schema.ToolInfo{
			Name:        t.Name,
			Desc:        t.Description,
			ParamsOneOf: schema.NewParamsOneOfByJSONSchema(&schemaValue),
		})
	}

	var chat model.ToolCallingChatModel
	wire := &responseWire{}
	started := time.Now()
	obs := &core.ModelObservation{Component: "eino-ark-v0.1.71"}
	if c.Fake != nil {
		obs.Component = "eino-fake"
	}
	defer func() {
		obs.DurationMS = time.Since(started).Milliseconds()
		reply.Observation = obs
		reply.Source = c.source()
		if c.Fake == nil {
			obs.HTTPStatus, reply.Usage, reply.Trace.UsagePresent, reply.Trace.ReasoningTokens, reply.Trace.ProviderRequestID = wire.observation()
			if reply.Trace.ReasoningTokens != nil {
				reply.Usage.ReasoningTokens = reply.Trace.ReasoningTokens
			}
		}
		status := obs.HTTPStatus
		if retErr != nil && (status == 429 || status == 502 || status == 503 || status == 504) {
			retErr = &core.ModelFailure{Code: "model_http_failed", Status: status, Retryable: true}
		}
	}()

	if c.Fake != nil {
		chat = c.Fake
	} else {
		if c.Credentials == nil {
			return reply, core.ErrInvalid
		}
		apiKey, baseURL, err := c.Credentials(ctx)
		if err != nil {
			return reply, err
		}
		if baseURL == "" {
			baseURL = req.Model.Endpoint
		}
		base := c.Base
		if base == nil {
			base = http.DefaultTransport
		}
		capture := &observedTransport{
			base:             base,
			wire:             wire,
			allowLargeBody:   hasImages,
			maxResponseBytes: maxResponseBodyBytesFor(req.Model.MaxOutputTokens),
		}
		zero := 0
		temperature := float32(req.Model.Temperature)
		output := req.Model.MaxOutputTokens
		timeout := c.Timeout
		if timeout == 0 {
			timeout = DefaultTimeout
		}
		client := &http.Client{
			Transport:     capture,
			Timeout:       timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		created, err := einoark.NewChatModel(ctx, &einoark.ChatModelConfig{
			APIKey:      apiKey,
			Model:       req.Model.ModelID,
			BaseURL:     baseURL,
			HTTPClient:  client,
			RetryTimes:  &zero,
			MaxTokens:   &output,
			Temperature: &temperature,
		})
		if err != nil {
			return reply, core.ErrProtocol
		}
		chat = created
	}
	if len(tools) > 0 {
		bound, err := chat.WithTools(tools)
		if err != nil {
			return reply, core.ErrProtocol
		}
		chat = bound
	}

	stream, err := chat.Stream(ctx, messages)
	if err != nil {
		if isContextOverflow(wire.httpStatus(), wire.errorBody(), err) {
			return reply, core.ErrOverflow
		}
		if isVisionUnsupported(wire.httpStatus(), wire.errorBody(), err) {
			return reply, core.ErrVisionUnsupported
		}
		return reply, fmt.Errorf("model_transport_failed: %w", err)
	}
	defer stream.Close()

	var msg streamedMessage
	defer func() {
		if value := msg.reasoning.String(); value != "" {
			reply.Trace.Reasoning = &value
		}
		if retErr != nil {
			reply.Message.Content = msg.content.String()
			if !msg.invalid {
				partial := msg.result()
				reply.Trace.ToolCalls = nativeToolCalls(partial.ToolCalls)
				if partial.ResponseMeta != nil {
					reply.FinishReason = partial.ResponseMeta.FinishReason
				}
			}
		}
	}()

	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return reply, fmt.Errorf("model_stream_failed: %w", err)
		}
		if chunk == nil {
			return reply, core.ErrProtocol
		}
		msg.add(chunk)
		if c.Fake != nil {
			obs.HTTPStatus = 200
		}
		if chunk.Content != "" || chunk.ReasoningContent != "" {
			if chunk.Content != "" && obs.FirstTokenMS == nil {
				ms := time.Since(started).Milliseconds()
				obs.FirstTokenMS = &ms
			}
			if onDelta != nil {
				if err := onDelta(core.TextDelta{Text: chunk.Content, Reasoning: chunk.ReasoningContent}); err != nil {
					return reply, err
				}
			}
		}
	}
	if c.Fake == nil && !wire.complete() {
		return reply, core.ErrProtocol
	}
	if msg.invalid || msg.metadata.ResponseMeta == nil {
		return reply, core.ErrProtocol
	}
	combined := msg.result()
	if combined.Role == "" {
		combined.Role = schema.Assistant
	}
	if combined.Role != schema.Assistant {
		return reply, core.ErrProtocol
	}
	native, _ := json.Marshal(combined)
	reply.Message = core.Message{Role: "assistant", Content: combined.Content, Native: native}
	reply.FinishReason = combined.ResponseMeta.FinishReason
	reply.Trace.ToolCalls = nativeToolCalls(combined.ToolCalls)
	for _, call := range combined.ToolCalls {
		reply.Message.ToolCalls = append(reply.Message.ToolCalls, core.ToolCall{
			ID:        call.ID,
			Name:      call.Function.Name,
			Arguments: call.Function.Arguments,
		})
	}
	if usage := combined.ResponseMeta.Usage; c.Fake != nil && usage != nil {
		reply.Trace.UsagePresent = true
		input, output := int64(usage.PromptTokens), int64(usage.CompletionTokens)
		reply.Usage.Input = &input
		reply.Usage.Output = &output
		reasoning := int64(usage.CompletionTokensDetails.ReasoningTokens)
		reply.Trace.ReasoningTokens = &reasoning
		reply.Usage.ReasoningTokens = &reasoning
		if usage.PromptTokenDetails.CachedTokens > 0 {
			v := int64(usage.PromptTokenDetails.CachedTokens)
			reply.Usage.CacheRead = &v
		}
	}
	return reply, nil
}

func nativeToolCalls(calls []schema.ToolCall) []core.NativeToolCall {
	result := make([]core.NativeToolCall, 0, len(calls))
	for _, call := range calls {
		result = append(result, core.NativeToolCall{
			ID:   call.ID,
			Type: call.Type,
			Function: core.NativeFunctionCall{
				Name:      call.Function.Name,
				Arguments: call.Function.Arguments,
			},
		})
	}
	return result
}

var _ core.ModelClient = (*Client)(nil)

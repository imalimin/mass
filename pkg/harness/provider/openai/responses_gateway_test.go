package openai_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	harnessctx "github.com/imalimin/mass/pkg/harness/context"
	"github.com/imalimin/mass/pkg/harness/core"
	"github.com/imalimin/mass/pkg/harness/memstore"
	"github.com/imalimin/mass/pkg/harness/model"
	"github.com/imalimin/mass/pkg/harness/provider/openai"
)

type roundTripFn func(*http.Request) (*http.Response, error)

func (f roundTripFn) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func sseResp(status int, reqID, body string) *http.Response {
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

// TestResponsesClientGatewayProjectorStatelessRoundTrip exercises the full
// ResponsesClient -> model.Gateway -> RunStore -> context.Projector -> Gateway -> ResponsesClient
// closed loop: streaming reasoning + function_call, Gateway protocol validation and
// internal UUID rewrite, ToolOutcome persistence, and stateless round-trip replay
// preserving upstream call_id on function_call_output.
func TestResponsesClientGatewayProjectorStatelessRoundTrip(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	sessionID := "sess-gw-e2e"
	runID := "run-gw-e2e"

	if err := store.Append(ctx, sessionID, core.Record{
		EventID:    uuid.NewString(),
		RunID:      runID,
		OccurredAt: time.Now().UTC(),
		Kind:       core.RecordUserTurn,
		UserTurn:   &core.UserTurnRecord{Text: "Check app.go"},
	}); err != nil {
		t.Fatalf("append user turn: %v", err)
	}

	var capturedBodies []map[string]any
	callNum := 0
	client := &openai.ResponsesClient{
		Credentials: func(context.Context) (string, string, error) {
			return "sk-test", "https://api.example.test/v1", nil
		},
		Base: roundTripFn(func(r *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read request body: %v", err)
				return sseResp(http.StatusBadRequest, "", ""), nil
			}
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("unmarshal request body: %v", err)
				return sseResp(http.StatusBadRequest, "", ""), nil
			}
			capturedBodies = append(capturedBodies, body)
			callNum++

			if callNum == 1 {
				return sseResp(http.StatusOK, "req-gw-1", strings.Join([]string{
					`event: response.created`,
					`data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`,
					``,
					`event: response.output_item.added`,
					`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}}`,
					``,
					`event: response.reasoning_summary_text.delta`,
					`data: {"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"Need to inspect app.go"}`,
					``,
					`event: response.output_item.done`,
					`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"Need to inspect app.go"}],"encrypted_content":"enc_blob_gw_1"}}`,
					``,
					`event: response.output_item.added`,
					`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_upstream_42","name":"read_file","arguments":""}}`,
					``,
					`event: response.function_call_arguments.delta`,
					`data: {"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"path\":\"app.go\"}"}`,
					``,
					`event: response.output_item.done`,
					`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_upstream_42","name":"read_file","arguments":"{\"path\":\"app.go\"}"}}`,
					``,
					`event: response.completed`,
					`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":150,"input_tokens_details":{"cached_tokens":32},"output_tokens":40,"output_tokens_details":{"reasoning_tokens":18}}}}`,
					``,
				}, "\n")), nil
			}

			return sseResp(http.StatusOK, "req-gw-2", strings.Join([]string{
				`event: response.created`,
				`data: {"type":"response.created","response":{"id":"resp_2","status":"in_progress"}}`,
				``,
				`event: response.output_text.delta`,
				`data: {"type":"response.output_text.delta","output_index":0,"delta":"Verified app.go."}`,
				``,
				`event: response.completed`,
				`data: {"type":"response.completed","response":{"id":"resp_2","status":"completed","usage":{"input_tokens":220,"output_tokens":14,"output_tokens_details":{"reasoning_tokens":4}}}}`,
				``,
			}, "\n")), nil
		}),
	}

	modelCfg := core.ModelConfig{
		Provider:        openai.ProviderResponses,
		ModelID:         "gpt-5",
		ContextWindow:   128000,
		MaxOutputTokens: 4096,
		ReasoningEffort: "high",
		MaxAttempts:     2,
	}
	runReq := core.RunRequest{
		SessionID:    sessionID,
		RunID:        runID,
		SystemPrompt: "Be concise.",
		Model:        modelCfg,
		Budget:       core.BudgetConfig{MaxInputTokens: 100000},
	}
	tools := []core.ToolSpec{{
		Name:        "read_file",
		Description: "Read a file",
		Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
	}}

	gw := &model.Gateway{
		Client:    client,
		Store:     store,
		SessionID: sessionID,
		RunID:     runID,
		Model:     modelCfg,
	}
	proj := &harnessctx.Projector{}

	// Step 1: Project user turn -> Gateway.Call -> ResponsesClient.Stream.
	recs1, err := store.LoadHistory(ctx, sessionID)
	if err != nil {
		t.Fatalf("load history #1: %v", err)
	}
	prep1, err := proj.Project(ctx, runReq, recs1, tools)
	if err != nil {
		t.Fatalf("project #1: %v", err)
	}
	reply1, err := gw.Call(ctx, prep1)
	if err != nil {
		t.Fatalf("Gateway.Call #1 failed: %v", err)
	}
	if reply1.FinishReason != "tool_calls" || len(reply1.Message.ToolCalls) != 1 {
		t.Fatalf("unexpected reply1: %+v", reply1)
	}
	tc := reply1.Message.ToolCalls[0]
	if tc.NativeID != "call_upstream_42" {
		t.Fatalf("expected NativeID=call_upstream_42, got %q", tc.NativeID)
	}
	if tc.ID == "" || tc.ID == tc.NativeID {
		t.Fatalf("expected Gateway to rewrite ToolCall.ID to internal UUID, got %q", tc.ID)
	}
	if _, err := uuid.Parse(tc.ID); err != nil {
		t.Fatalf("expected rewritten ToolCall.ID to be a valid UUID, got %q: %v", tc.ID, err)
	}
	if tc.ResponseEventID != reply1.ResponseEventID {
		t.Fatalf("expected ResponseEventID=%q, got %q", reply1.ResponseEventID, tc.ResponseEventID)
	}
	if reply1.Trace.Reasoning == nil || *reply1.Trace.Reasoning != "Need to inspect app.go" {
		t.Fatalf("expected reasoning summary preserved, got %+v", reply1.Trace.Reasoning)
	}
	if reply1.Usage.ReasoningTokens == nil || *reply1.Usage.ReasoningTokens != 18 {
		t.Fatalf("expected reasoning tokens=18, got %+v", reply1.Usage)
	}

	// Persist ToolOutcome using the Gateway-rewritten internal UUID as CallID.
	if err := store.Append(ctx, sessionID, core.Record{
		EventID:    uuid.NewString(),
		RunID:      runID,
		OccurredAt: time.Now().UTC(),
		Kind:       core.RecordToolOutcome,
		ToolOutcome: &core.ToolOutcomeRecord{
			CallID:          tc.ID,
			NativeCallID:    tc.NativeID,
			ResponseEventID: tc.ResponseEventID,
			ToolName:        tc.Name,
			Status:          "completed",
			SideEffect:      "none",
			Complete:        true,
			Data:            json.RawMessage(`{"content":"package main"}`),
		},
	}); err != nil {
		t.Fatalf("append tool outcome: %v", err)
	}

	// Step 2: Project full history -> Gateway.Call -> verify stateless replay wire format.
	recs2, err := store.LoadHistory(ctx, sessionID)
	if err != nil {
		t.Fatalf("load history #2: %v", err)
	}
	prep2, err := proj.Project(ctx, runReq, recs2, tools)
	if err != nil {
		t.Fatalf("project #2: %v", err)
	}
	reply2, err := gw.Call(ctx, prep2)
	if err != nil {
		t.Fatalf("Gateway.Call #2 failed: %v", err)
	}
	if reply2.FinishReason != "stop" || reply2.Message.Content != "Verified app.go." {
		t.Fatalf("unexpected reply2: %+v", reply2)
	}

	if len(capturedBodies) != 2 {
		t.Fatalf("expected 2 upstream requests, got %d", len(capturedBodies))
	}
	input2, _ := capturedBodies[1]["input"].([]any)
	// Expected: user message, reasoning(enc_blob_gw_1), function_call(call_upstream_42), function_call_output(call_upstream_42).
	if len(input2) != 4 {
		raw, _ := json.Marshal(input2)
		t.Fatalf("expected 4 input items on step 2, got %d: %s", len(input2), raw)
	}
	if rItem, _ := input2[1].(map[string]any); rItem["type"] != "reasoning" || rItem["encrypted_content"] != "enc_blob_gw_1" {
		t.Fatalf("expected encrypted reasoning item at input[1], got %+v", input2[1])
	}
	if fcItem, _ := input2[2].(map[string]any); fcItem["type"] != "function_call" || fcItem["call_id"] != "call_upstream_42" {
		t.Fatalf("expected function_call with upstream call_id at input[2], got %+v", input2[2])
	}
	if fcoItem, _ := input2[3].(map[string]any); fcoItem["type"] != "function_call_output" || fcoItem["call_id"] != "call_upstream_42" {
		t.Fatalf("expected function_call_output with upstream call_id at input[3], got %+v", input2[3])
	}
}

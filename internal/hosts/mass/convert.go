package mass

import (
	"encoding/json"
	"errors"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/pkg/harness"
)

func runImagesToHarness(in []run.ImagePart) []harness.ImagePart {
	if len(in) == 0 {
		return nil
	}
	out := make([]harness.ImagePart, len(in))
	for i, img := range in {
		out[i] = harness.ImagePart{
			AttachmentID: img.AttachmentID,
			Name:         img.Name,
			MediaType:    img.MediaType,
			Path:         img.Path,
			Size:         img.Size,
			Width:        img.Width,
			Height:       img.Height,
			Detail:       img.Detail,
			Ref: harness.BlobRef{
				ID:        img.Ref.ObjectID,
				SHA256:    img.Ref.SHA256,
				MediaType: img.MediaType,
				Size:      img.Size,
				Path:      img.Path,
			},
		}
	}
	return out
}

func harnessImagesToRun(in []harness.ImagePart) []run.ImagePart {
	if len(in) == 0 {
		return nil
	}
	out := make([]run.ImagePart, len(in))
	for i, img := range in {
		out[i] = run.ImagePart{
			AttachmentID: img.AttachmentID,
			Name:         img.Name,
			MediaType:    img.MediaType,
			Path:         img.Path,
			Size:         img.Size,
			Width:        img.Width,
			Height:       img.Height,
			Detail:       img.Detail,
			Ref: storage.Ref{
				Role:     "tool_image",
				ObjectID: img.Ref.ID,
				SHA256:   img.Ref.SHA256,
			},
		}
	}
	return out
}

func runSpillToHarness(sp run.SpilledOutput) harness.SpilledOutput {
	return harness.SpilledOutput{
		Field:            sp.Field,
		Path:             sp.Path,
		Bytes:            sp.Bytes,
		Lines:            sp.Lines,
		SHA256:           sp.SHA256,
		CaptureTruncated: sp.CaptureTruncated,
	}
}

func runSpillsToHarness(in []run.SpilledOutput) []harness.SpilledOutput {
	if len(in) == 0 {
		return nil
	}
	out := make([]harness.SpilledOutput, len(in))
	for i, sp := range in {
		out[i] = runSpillToHarness(sp)
	}
	return out
}

func harnessSpillsToRun(in []harness.SpilledOutput) []run.SpilledOutput {
	if len(in) == 0 {
		return nil
	}
	out := make([]run.SpilledOutput, len(in))
	for i, sp := range in {
		out[i] = run.SpilledOutput{
			Field:            sp.Field,
			Path:             sp.Path,
			Bytes:            sp.Bytes,
			Lines:            sp.Lines,
			SHA256:           sp.SHA256,
			CaptureTruncated: sp.CaptureTruncated,
		}
	}
	return out
}

func runToolResultToHarness(res run.ToolResult) harness.ToolResult {
	return harness.ToolResult{
		CallID:         res.CallID,
		Status:         res.Status,
		Data:           res.Data,
		Error:          res.Error,
		SideEffect:     res.SideEffect,
		Complete:       res.Complete,
		Truncated:      res.Truncated,
		SpilledOutputs: runSpillsToHarness(res.SpilledOutputs),
		Images:         runImagesToHarness(res.Images),
	}
}

func harnessToolOutcomeToRun(out harness.ToolOutcomeRecord) run.ToolResult {
	data := out.Data
	if len(data) == 0 {
		data = json.RawMessage(`{}`)
	}
	return run.ToolResult{
		CallID:         out.CallID,
		Status:         out.Status,
		Data:           data,
		Error:          out.Error,
		SideEffect:     out.SideEffect,
		Complete:       out.Complete,
		Truncated:      out.Truncated,
		SpilledOutputs: harnessSpillsToRun(out.SpilledOutputs),
		Images:         harnessImagesToRun(out.Images),
		SourceRefs:     []storage.Ref{},
	}
}

func runUsageToHarness(u run.Usage) harness.Usage {
	return harness.Usage{
		Input:      u.Input,
		Output:     u.Output,
		CacheRead:  u.CacheRead,
		CacheWrite: u.CacheWrite,
	}
}

func harnessUsageToRun(u harness.Usage) run.Usage {
	return run.Usage{
		Input:      u.Input,
		Output:     u.Output,
		CacheRead:  u.CacheRead,
		CacheWrite: u.CacheWrite,
	}
}

func harnessObsToRun(o *harness.ModelObservation) *run.ModelObservation {
	if o == nil {
		return nil
	}
	cp := run.ModelObservation{
		DurationMS:   o.DurationMS,
		FirstTokenMS: o.FirstTokenMS,
		HTTPStatus:   o.HTTPStatus,
		Component:    o.Component,
	}
	if cp.Component == "" {
		cp.Component = "model"
	}
	return &cp
}

func runObsToHarness(o *run.ModelObservation) *harness.ModelObservation {
	if o == nil {
		return nil
	}
	return &harness.ModelObservation{
		DurationMS:   o.DurationMS,
		FirstTokenMS: o.FirstTokenMS,
		HTTPStatus:   o.HTTPStatus,
		Component:    o.Component,
	}
}

func runMessageToHarness(m run.Message) harness.Message {
	out := harness.Message{
		Role:       m.Role,
		Content:    m.Content,
		ToolCallID: m.ToolCallID,
		Native:     m.Native,
	}
	if len(m.Parts) > 0 {
		out.Parts = make([]harness.ContentPart, len(m.Parts))
		for i, p := range m.Parts {
			cp := harness.ContentPart{Type: p.Type, Text: p.Text}
			if p.Image != nil {
				imgs := runImagesToHarness([]run.ImagePart{*p.Image})
				cp.Image = &imgs[0]
			}
			out.Parts[i] = cp
		}
	}
	if len(m.ToolCalls) > 0 {
		out.ToolCalls = make([]harness.ToolCall, len(m.ToolCalls))
		for i, c := range m.ToolCalls {
			out.ToolCalls[i] = harness.ToolCall{
				ID:              c.ID,
				NativeID:        c.NativeID,
				Name:            c.Name,
				Arguments:       c.Arguments,
				ArgumentsSHA256: c.ArgumentsSHA256,
				ResponseEventID: c.ResponseEventID,
			}
		}
	}
	return out
}

func harnessMessageToRun(m harness.Message) run.Message {
	out := run.Message{
		Role:       m.Role,
		Content:    m.Content,
		ToolCallID: m.ToolCallID,
		Native:     m.Native,
	}
	if len(m.Parts) > 0 {
		out.Parts = make([]run.ContentPart, len(m.Parts))
		for i, p := range m.Parts {
			cp := run.ContentPart{Type: p.Type, Text: p.Text}
			if p.Image != nil {
				imgs := harnessImagesToRun([]harness.ImagePart{*p.Image})
				cp.Image = &imgs[0]
			}
			out.Parts[i] = cp
		}
	}
	if len(m.ToolCalls) > 0 {
		out.ToolCalls = make([]run.Call, len(m.ToolCalls))
		for i, c := range m.ToolCalls {
			out.ToolCalls[i] = run.Call{
				ID:              c.ID,
				NativeID:        c.NativeID,
				Name:            c.Name,
				Arguments:       c.Arguments,
				ArgumentsSHA256: c.ArgumentsSHA256,
				ResponseEventID: c.ResponseEventID,
			}
		}
	}
	return out
}

func harnessReplyToRun(r harness.ModelReply, defaultSource string) run.Reply {
	src := normalizeSource(r.Source, defaultSource)
	nativeCalls := make([]run.NativeToolCall, 0, len(r.Trace.ToolCalls))
	for _, tc := range r.Trace.ToolCalls {
		nativeCalls = append(nativeCalls, run.NativeToolCall{
			ID:   tc.ID,
			Type: tc.Type,
			Function: run.NativeFunctionCall{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		})
	}
	if len(nativeCalls) == 0 {
		nativeCalls = nil
	}
	return run.Reply{
		MessageID:       r.MessageID,
		Message:         harnessMessageToRun(r.Message),
		FinishReason:    r.FinishReason,
		Usage:           harnessUsageToRun(r.Usage),
		Observation:     harnessObsToRun(r.Observation),
		Source:          src,
		ResponseEventID: r.ResponseEventID,
		Trace: run.ModelTrace{
			ProviderRequestID: r.Trace.ProviderRequestID,
			Reasoning:         r.Trace.Reasoning,
			ToolCalls:         nativeCalls,
			UsagePresent:      r.Trace.UsagePresent,
			ReasoningTokens:   r.Trace.ReasoningTokens,
		},
	}
}

func harnessBlocksToRun(in []harness.ContextBlock) []run.ContextBlock {
	if len(in) == 0 {
		return nil
	}
	out := make([]run.ContextBlock, len(in))
	for i, b := range in {
		ids := b.EventIDs
		if ids == nil {
			ids = []string{}
		}
		out[i] = run.ContextBlock{
			Start:    b.Start,
			End:      b.End,
			EventIDs: ids,
			Refs:     []storage.Ref{},
			Digest:   b.Digest,
			Reason:   b.Reason,
			RunID:    b.RunID,
			Sequence: b.Sequence,
		}
	}
	return out
}

func runBlocksToHarness(in []run.ContextBlock) []harness.ContextBlock {
	if len(in) == 0 {
		return nil
	}
	out := make([]harness.ContextBlock, len(in))
	for i, b := range in {
		out[i] = harness.ContextBlock{
			Start:    b.Start,
			End:      b.End,
			EventIDs: b.EventIDs,
			Digest:   b.Digest,
			Reason:   b.Reason,
			RunID:    b.RunID,
			Sequence: b.Sequence,
		}
	}
	return out
}

func harnessPreparedToRun(s run.Snapshot, p harness.PreparedContext) run.Prepared {
	tools := make([]run.ToolSpec, 0, len(p.Tools))
	for _, t := range p.Tools {
		ver := t.Version
		if ver == "" {
			ver = "1"
		}
		tools = append(tools, run.ToolSpec{
			Name:         t.Name,
			Version:      ver,
			Description:  t.Description,
			Schema:       t.Schema,
			ResultSchema: t.ResultSchema,
		})
	}
	msgs := make([]run.Message, 0, len(p.Messages))
	for _, m := range p.Messages {
		msgs = append(msgs, harnessMessageToRun(m))
	}
	through := p.Meta.Through
	if through < 1 {
		through = 1
	}
	epoch := p.Meta.Epoch
	if epoch < 1 {
		epoch = 1
	}
	purpose := p.Meta.Purpose
	if purpose == "" {
		purpose = "task"
	}
	toolsSHA := p.Meta.ToolsSHA256
	if toolsSHA == "" {
		toolsSHA = journal.Digest(tools)
	}
	effSHA := p.Meta.EffectiveConfigSHA
	if effSHA == "" {
		effSHA = configDigest(s)
	}
	return run.Prepared{
		ID:            p.Meta.ID,
		EventID:       p.Meta.EventID,
		Fingerprint:   p.Meta.Fingerprint,
		ContentDigest: p.Meta.ContentDigest,
		Messages:      msgs,
		Tools:         tools,
		InputTokens:   p.Meta.InputTokens,
		ImageTokens:   p.Meta.ImageTokens,
		WireBytes:     p.Meta.WireBytes,
		Spec: run.ProjectionSpec{
			Purpose:               purpose,
			Through:               through,
			Counter:               "usage-calibrated-v3",
			Renderer:              "mass-context-v4",
			Parser:                1,
			Policy:                "tool-summary-v1",
			Epoch:                 epoch,
			ParentID:              p.Meta.ParentID,
			SummaryThrough:        p.Meta.SummaryThrough,
			PrefixChangeReason:    p.Meta.PrefixChangeReason,
			OutputTokens:          s.Definition.OutputTokens,
			DefinitionSHA256:      s.DefinitionRef.SHA256,
			ModelSHA256:           p.Meta.ModelSHA256,
			ToolsSHA256:           toolsSHA,
			EffectiveConfigSHA256: effSHA,
			Blocks:                harnessBlocksToRun(p.Meta.Blocks),
			SourceEventIDs:        collectSourceIDs(p.Meta.Blocks),
		},
	}
}

func runPreparedToMeta(p run.Prepared) harness.ProjectionMeta {
	return harness.ProjectionMeta{
		ID:                 p.ID,
		EventID:            p.EventID,
		Fingerprint:        p.Fingerprint,
		ContentDigest:      p.ContentDigest,
		Purpose:            p.Spec.Purpose,
		Through:            p.Spec.Through,
		Epoch:              p.Spec.Epoch,
		ParentID:           p.Spec.ParentID,
		SummaryThrough:     p.Spec.SummaryThrough,
		PrefixChangeReason: p.Spec.PrefixChangeReason,
		ModelSHA256:        p.Spec.ModelSHA256,
		ToolsSHA256:        p.Spec.ToolsSHA256,
		EffectiveConfigSHA: p.Spec.EffectiveConfigSHA256,
		Blocks:             runBlocksToHarness(p.Spec.Blocks),
		InputTokens:        p.InputTokens,
		ImageTokens:        p.ImageTokens,
		WireBytes:          p.WireBytes,
	}
}

func harnessSummaryToRun(sm harness.ContextSummary, prevRef *storage.Ref) run.ContextSummary {
	srcIDs := sm.SourceEventIDs
	if srcIDs == nil {
		srcIDs = []string{}
	}
	return run.ContextSummary{
		Scope:           sm.Scope,
		CallID:          sm.CallID,
		ArchivePath:     sm.ArchivePath,
		ArchiveSHA256:   sm.ArchiveSHA256,
		ArchiveBytes:    sm.ArchiveBytes,
		Text:            sm.Text,
		SourceEventIDs:  srcIDs,
		Blocks:          harnessBlocksToRun(sm.Blocks),
		PreviousRef:     prevRef,
		Through:         sm.Through,
		ResponseEventID: sm.ResponseEventID,
		ProjectionID:    sm.ProjectionID,
		Policy:          sm.Policy,
	}
}

func runSummaryToHarness(sm run.ContextSummary) harness.ContextSummary {
	return harness.ContextSummary{
		Scope:           sm.Scope,
		CallID:          sm.CallID,
		ArchivePath:     sm.ArchivePath,
		ArchiveSHA256:   sm.ArchiveSHA256,
		ArchiveBytes:    sm.ArchiveBytes,
		Text:            sm.Text,
		SourceEventIDs:  sm.SourceEventIDs,
		Blocks:          runBlocksToHarness(sm.Blocks),
		Through:         sm.Through,
		ResponseEventID: sm.ResponseEventID,
		ProjectionID:    sm.ProjectionID,
		Policy:          sm.Policy,
	}
}

func harnessPendingToRun(p *harness.PendingInteraction) *run.PendingInteraction {
	if p == nil {
		return nil
	}
	qs := make([]run.Question, len(p.Questions))
	for i, q := range p.Questions {
		opts := make([]run.QuestionOption, len(q.Options))
		for j, o := range q.Options {
			opts[j] = run.QuestionOption{Label: o.Label, Description: o.Description}
		}
		qs[i] = run.Question{
			ID:          q.ID,
			Header:      q.Header,
			Prompt:      q.Prompt,
			Type:        q.Type,
			Options:     opts,
			AllowCustom: q.AllowCustom,
			Required:    q.Required,
		}
	}
	return &run.PendingInteraction{
		CallID:          p.CallID,
		ToolCallID:      p.ToolCallID,
		ResponseEventID: p.ResponseEventID,
		Questions:       qs,
		PausedAt:        p.PausedAt,
		ExpiresAt:       p.ExpiresAt,
	}
}

func harnessSubagentProgressToRun(p harness.SubagentProgress) run.SubagentProgress {
	return run.SubagentProgress{
		SubagentID:     p.SubagentID,
		ParentCallID:   p.ParentCallID,
		Role:           p.Role,
		AgentAlias:     p.AgentAlias,
		ResumedFrom:    p.ResumedFrom,
		Mode:           p.Mode,
		Status:         p.Status,
		StepsCompleted: p.StepsCompleted,
		ActiveTool:     p.ActiveTool,
		Usage:          harnessUsageToRun(p.Usage),
		DurationMS:     p.DurationMS,
		Error:          p.Error,
	}
}

func harnessSubagentTurnToTrace(s run.Snapshot, turn harness.SubagentTurn) trace.SubagentRecord {
	var traceUsage *trace.Usage
	u := turn.Usage
	if u.Input != nil || u.Output != nil || u.CacheRead != nil || u.CacheWrite != nil || u.ReasoningTokens != nil {
		traceUsage = &trace.Usage{
			InputTokens:       int64Val(u.Input),
			InputCachedTokens: int64Val(u.CacheRead),
			OutputTokens:      int64Val(u.Output),
			ReasoningTokens:   int64Val(u.ReasoningTokens),
		}
	}

	// Build trace.SubagentStep list from turn.Records by pairing AssistantStep with ToolOutcome.
	outcomesByResp := map[string][]harness.ToolOutcomeRecord{}
	for _, rec := range turn.Records {
		if rec.Kind == harness.RecordToolOutcome && rec.ToolOutcome != nil {
			outcomesByResp[rec.ToolOutcome.ResponseEventID] = append(outcomesByResp[rec.ToolOutcome.ResponseEventID], *rec.ToolOutcome)
		}
	}

	var steps []trace.SubagentStep
	var summaries []trace.SubagentSummary
	for _, rec := range turn.Records {
		switch rec.Kind {
		case harness.RecordContextSummary:
			if rec.ContextSummary != nil {
				evID := rec.EventID
				if evID == "" {
					evID = uuid.NewString()
				}
				summaries = append(summaries, trace.SubagentSummary{
					AfterSteps: len(steps),
					EventID:    evID,
					ContentID:  uuid.NewString(),
					Summary:    harnessSummaryToRun(rec.ContextSummary.Summary, nil),
				})
			}
		case harness.RecordAssistantStep:
			if rec.AssistantStep == nil {
				continue
			}
			st := rec.AssistantStep
			var mUsage *trace.Usage
			if st.Usage.Input != nil || st.Usage.Output != nil || st.Usage.CacheRead != nil || st.Usage.ReasoningTokens != nil {
				mUsage = &trace.Usage{
					InputTokens:       int64Val(st.Usage.Input),
					InputCachedTokens: int64Val(st.Usage.CacheRead),
					OutputTokens:      int64Val(st.Usage.Output),
					ReasoningTokens:   int64Val(st.Usage.ReasoningTokens),
				}
			}
			nativeCalls := make([]run.NativeToolCall, 0, len(st.Message.ToolCalls))
			for _, tc := range st.Message.ToolCalls {
				id := tc.NativeID
				if id == "" {
					id = tc.ID
				}
				nativeCalls = append(nativeCalls, run.NativeToolCall{
					ID:   id,
					Type: "function",
					Function: run.NativeFunctionCall{
						Name:      tc.Name,
						Arguments: tc.Arguments,
					},
				})
			}
			var durMS int64
			var firstMS *int64
			var httpStatus int
			var component string
			if st.Observation != nil {
				durMS = st.Observation.DurationMS
				firstMS = st.Observation.FirstTokenMS
				httpStatus = st.Observation.HTTPStatus
				component = st.Observation.Component
			}
			var tools []trace.Tool
			outcomeByCall := map[string]harness.ToolOutcomeRecord{}
			for _, o := range outcomesByResp[rec.EventID] {
				outcomeByCall[o.CallID] = o
			}
			for _, tc := range st.Message.ToolCalls {
				tr := trace.Tool{
					CallID:       tc.ID,
					NativeCallID: tc.NativeID,
					Name:         tc.Name,
					Arguments:    json.RawMessage(tc.Arguments),
					Status:       "not_started",
				}
				if o, ok := outcomeByCall[tc.ID]; ok {
					tr.Status = o.Status
					tr.DurationMS = o.DurationMS
					raw, _ := json.Marshal(harnessToolOutcomeToRun(o))
					tr.Result = raw
				}
				tools = append(tools, tr)
			}
			var prepared *run.Prepared
			if st.Projection != nil {
				p := harnessPreparedToRun(s, harness.PreparedContext{Meta: *st.Projection})
				prepared = &p
			}
			steps = append(steps, trace.SubagentStep{
				Step:              st.Step,
				AttemptID:         st.AttemptID,
				RetryOf:           st.RetryOf,
				Purpose:           st.Purpose,
				StartedAt:         rec.OccurredAt,
				StartID:           uuid.NewString(),
				EventID:           rec.EventID,
				MessageID:         st.MessageID,
				ProjectionEventID: st.ProjectionEventID,
				Component:         component,
				Context:           prepared,
				NativeMessage:     st.Message.Native,
				Model: trace.Model{
					ID:           s.Definition.Model.ModelID,
					Status:       st.Status,
					HTTPStatus:   httpStatus,
					DurationMS:   durMS,
					FirstTextMS:  firstMS,
					FinishReason: st.FinishReason,
					Text:         st.Message.Content,
					Reasoning:    st.Reasoning,
					ToolCalls:    nativeCalls,
					Usage:        mUsage,
					Error:        st.Error,
				},
				Tools: tools,
			})
		}
	}

	return trace.SubagentRecord{
		UserEventID:      turn.UserEventID,
		SubagentID:       turn.SubagentID,
		ParentCallID:     turn.ParentCallID,
		ParentSubagentID: turn.ParentSubagentID,
		Depth:            turn.Depth,
		Role:             turn.Role,
		AgentAlias:       turn.AgentAlias,
		AgentID:          turn.AgentID,
		VersionID:        turn.VersionID,
		ResumedFrom:      turn.ResumedFrom,
		Mode:             turn.Mode,
		Tools:            turn.Tools,
		Task:             turn.Task,
		Instructions:     turn.Instructions,
		StartedAt:        turn.StartedAt,
		FinishedAt:       turn.FinishedAt,
		DurationMS:       turn.DurationMS,
		Status:           turn.Status,
		Error:            turn.Error,
		SideEffect:       turn.SideEffect,
		StepsUsed:        turn.StepsUsed,
		FinalEventID:     turn.FinalEventID,
		TouchedFiles:     turn.TouchedFiles,
		Usage:            traceUsage,
		Steps:            steps,
		Summaries:        summaries,
	}
}

func traceSubagentHistoryToHarness(hist trace.SubagentHistory) harness.SubagentHistory {
	turns := make([]harness.SubagentTurn, 0, len(hist.Turns))
	var seq int64
	for _, t := range hist.Turns {
		var records []harness.Record
		seq++
		userEvID := t.UserEventID
		if userEvID == "" {
			userEvID = uuid.NewString()
		}
		records = append(records, harness.Record{
			Sequence: seq,
			EventID:  userEvID,
			RunID:    hist.SubagentID,
			Kind:     harness.RecordUserTurn,
			UserTurn: &harness.UserTurnRecord{Text: t.Task},
		})
		summaries := t.Summaries
		for i := 0; i <= len(t.Steps); i++ {
			for len(summaries) > 0 && summaries[0].AfterSteps == i {
				sm := summaries[0]
				summaries = summaries[1:]
				seq++
				records = append(records, harness.Record{
					Sequence:       seq,
					EventID:        sm.EventID,
					RunID:          hist.SubagentID,
					Kind:           harness.RecordContextSummary,
					ContextSummary: &harness.ContextSummaryRecord{Summary: runSummaryToHarness(sm.Summary)},
				})
			}
			if i == len(t.Steps) {
				break
			}
			st := t.Steps[i]
			if st.Model.Status != "succeeded" {
				continue
			}
			seq++
			respEvID := st.EventID
			if respEvID == "" {
				respEvID = uuid.NewString()
			}
			calls := make([]harness.ToolCall, 0, len(st.Tools))
			for _, tl := range st.Tools {
				calls = append(calls, harness.ToolCall{
					ID:              tl.CallID,
					NativeID:        tl.NativeCallID,
					Name:            tl.Name,
					Arguments:       string(tl.Arguments),
					ResponseEventID: respEvID,
				})
			}
			var u harness.Usage
			if st.Model.Usage != nil {
				in, out, cached, reasoning := st.Model.Usage.InputTokens, st.Model.Usage.OutputTokens, st.Model.Usage.InputCachedTokens, st.Model.Usage.ReasoningTokens
				u = harness.Usage{Input: &in, Output: &out, CacheRead: &cached, ReasoningTokens: &reasoning}
			}
			var proj *harness.ProjectionMeta
			if st.Context != nil {
				m := runPreparedToMeta(*st.Context)
				proj = &m
			}
			records = append(records, harness.Record{
				Sequence:   seq,
				EventID:    respEvID,
				RunID:      hist.SubagentID,
				OccurredAt: st.StartedAt,
				Kind:       harness.RecordAssistantStep,
				AssistantStep: &harness.AssistantStepRecord{
					Step:              st.Step,
					AttemptID:         st.AttemptID,
					RetryOf:           st.RetryOf,
					MessageID:         st.MessageID,
					ProjectionEventID: st.ProjectionEventID,
					Purpose:           st.Purpose,
					Status:            st.Model.Status,
					FinishReason:      st.Model.FinishReason,
					Message: harness.Message{
						Role:      "assistant",
						Content:   st.Model.Text,
						ToolCalls: calls,
						Native:    st.NativeMessage,
					},
					Reasoning:  st.Model.Reasoning,
					Usage:      u,
					Projection: proj,
				},
			})
			for _, tl := range st.Tools {
				if len(tl.Result) == 0 {
					continue
				}
				var tr run.ToolResult
				if json.Unmarshal(tl.Result, &tr) != nil {
					continue
				}
				records = append(records, harness.Record{
					Sequence: seq,
					EventID:  uuid.NewString(),
					RunID:    hist.SubagentID,
					Kind:     harness.RecordToolOutcome,
					ToolOutcome: &harness.ToolOutcomeRecord{
						CallID:          tl.CallID,
						NativeCallID:    tl.NativeCallID,
						ResponseEventID: respEvID,
						ToolName:        tl.Name,
						Status:          tr.Status,
						Error:           tr.Error,
						SideEffect:      tr.SideEffect,
						DurationMS:      tl.DurationMS,
						Complete:        tr.Complete,
						Truncated:       tr.Truncated,
						Data:            tr.Data,
						SpilledOutputs:  runSpillsToHarness(tr.SpilledOutputs),
						Images:          runImagesToHarness(tr.Images),
					},
				})
			}
		}
		turns = append(turns, harness.SubagentTurn{
			UserEventID: userEvID,
			SubagentID:  hist.SubagentID,
			Task:        t.Task,
			Records:     records,
		})
	}
	return harness.SubagentHistory{
		SubagentID:   hist.SubagentID,
		Role:         hist.Role,
		Mode:         hist.Mode,
		Tools:        hist.Tools,
		Instructions: hist.Instructions,
		AgentAlias:   hist.AgentAlias,
		AgentID:      hist.AgentID,
		VersionID:    hist.VersionID,
		Turns:        turns,
	}
}

func mapHarnessError(err error) error {
	if err == nil {
		return nil
	}
	var mf *harness.ModelFailure
	if errors.As(err, &mf) {
		return &run.ModelFailure{Code: mf.Code, Status: mf.Status, Retryable: mf.Retryable}
	}
	var te *harness.ToolError
	if errors.As(err, &te) {
		return run.ToolFailure(te.Code, te.Effect)
	}
	switch {
	case errors.Is(err, harness.ErrCancelled):
		return run.ErrCancelled
	case errors.Is(err, harness.ErrBudget):
		return run.ErrBudget
	case errors.Is(err, harness.ErrOverflow):
		return run.ErrOverflow
	case errors.Is(err, harness.ErrUnavailable):
		return run.ErrUnavailable
	case errors.Is(err, harness.ErrProtocol):
		return run.ErrProtocol
	case errors.Is(err, harness.ErrOutputTruncated):
		return run.ErrOutputTruncated
	case errors.Is(err, harness.ErrUnknownEffect):
		return run.ErrUnknownEffect
	case errors.Is(err, harness.ErrCodeTimeout):
		return run.ErrCodeTimeout
	case errors.Is(err, harness.ErrNetworkTimeout):
		return run.ErrNetworkTimeout
	case errors.Is(err, harness.ErrTool):
		return run.ErrTool
	case errors.Is(err, harness.ErrVisionUnsupported):
		return run.ErrVisionUnsupported
	case errors.Is(err, harness.ErrInvalid):
		return storage.ErrInvalid
	case errors.Is(err, harness.ErrConflict):
		return storage.ErrConflict
	case errors.Is(err, harness.ErrIntegrity):
		return storage.ErrIntegrity
	case errors.Is(err, harness.ErrWorkspace):
		return storage.ErrWorkspace
	case errors.Is(err, harness.ErrVerificationFailed):
		return harness.ErrVerificationFailed
	default:
		return err
	}
}

func harnessModelConfig(s run.Snapshot) harness.ModelConfig {
	maxOutput := s.Definition.OutputTokens
	if maxOutput <= 0 {
		maxOutput = s.Definition.Model.MaxOutputTokens
	}
	maxAttempts := s.Definition.ModelAttempts
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	return harness.ModelConfig{
		Provider:        s.Definition.Model.Provider,
		ModelID:         s.Definition.Model.ModelID,
		Endpoint:        s.Definition.Model.Endpoint,
		ContextWindow:   s.Definition.Model.ContextWindow,
		MaxOutputTokens: maxOutput,
		Temperature:     s.Definition.Model.Temperature,
		MaxAttempts:     maxAttempts,
	}
}

func configDigest(s run.Snapshot) string {
	return journal.Digest(struct {
		Model         run.ModelConfig
		Definition    string
		Input, Output int
		Compression   string
	}{s.Definition.Model, s.DefinitionRef.SHA256, s.Definition.MaxInputTokens, s.Definition.OutputTokens, s.Definition.Compression})
}

func collectSourceIDs(blocks []harness.ContextBlock) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, b := range blocks {
		for _, id := range b.EventIDs {
			if id != "" && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

func previewText(text string) string {
	if len(text) <= 8192 {
		return text
	}
	text = text[:8192]
	for len(text) > 0 && !utf8.ValidString(text) {
		text = text[:len(text)-1]
	}
	return text
}

func normalizeSource(src, fallback string) string {
	switch src {
	case "ark", "fake", "openai":
		return src
	}
	switch fallback {
	case "ark", "fake", "openai":
		return fallback
	default:
		return "ark"
	}
}

func int64Val(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

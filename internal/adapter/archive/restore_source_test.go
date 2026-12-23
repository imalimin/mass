package archive

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
)

func TestRestoreStepPreservesModelProviderSource(t *testing.T) {
	tests := []struct {
		name     string
		provider string
		want     string
	}{
		{name: "openai-responses", provider: run.ModelProviderOpenAIResponses, want: run.ModelProviderOpenAIResponses},
		{name: "openai", provider: run.ModelProviderOpenAI, want: run.ModelProviderOpenAI},
		{name: "empty_defaults_to_ark", provider: "", want: run.ModelProviderArk},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rt := &Runtime{}
			spaceID := storage.NewShortID()
			sessionID := storage.NewShortID()
			runID := uuid.NewString()
			actorID := uuid.NewString()
			startID := uuid.NewString()
			eventID := uuid.NewString()
			attemptID := uuid.NewString()
			msgID := uuid.NewString()
			projID := uuid.NewString()

			conv := &conversation{
				conversationState: conversationState{
					session: run.Session{ID: sessionID, SpaceID: spaceID},
					runs: map[string]*runState{
						runID: {
							view: run.View{
								Snapshot: run.Snapshot{
									ID:        runID,
									SpaceID:   spaceID,
									SessionID: sessionID,
									ActorID:   actorID,
									Definition: run.Definition{
										Model: run.ModelConfig{Provider: tc.provider, ModelID: "gpt-5"},
									},
								},
								Status: "queued",
							},
						},
					},
					blobs:      map[string]Ref{},
					inlineKeys: map[string]struct{}{},
					toolKeys:   map[string]struct{}{},
				},
			}

			step := sessionlog.Step{
				Header:            sessionlog.Header{RunID: runID},
				Step:              1,
				AttemptID:         attemptID,
				Purpose:           "task",
				StartID:           startID,
				EventID:           eventID,
				MessageID:         msgID,
				ProjectionEventID: projID,
				StartedAt:         time.Now().UTC(),
				Model: trace.Model{
					ID:           "gpt-5",
					Status:       "succeeded",
					Text:         "hello",
					FinishReason: "stop",
					DurationMS:   120,
				},
			}

			rt.restoreStep(conv, step)

			var gotAttemptSource string
			var responseContentID string
			for _, ev := range conv.events {
				switch ev.Type {
				case "model.attempt.started":
					var data journal.AttemptData
					if err := json.Unmarshal(ev.Data, &data); err != nil {
						t.Fatalf("unmarshal attempt data: %v", err)
					}
					gotAttemptSource = data.Source
				case "model.response.completed":
					var data journal.ResponseData
					if err := json.Unmarshal(ev.Data, &data); err != nil {
						t.Fatalf("unmarshal response data: %v", err)
					}
					responseContentID = data.ContentID
				}
			}
			if gotAttemptSource != tc.want {
				t.Fatalf("attempt source = %q, want %q", gotAttemptSource, tc.want)
			}
			if responseContentID == "" {
				t.Fatal("expected model.response.completed event")
			}
			rawVal, ok := rt.inline.Load(spaceID + "/" + responseContentID)
			if !ok {
				t.Fatalf("expected inline model.response object %s", responseContentID)
			}
			var reply run.Reply
			if err := json.Unmarshal(rawVal.(inline).raw, &reply); err != nil {
				t.Fatalf("unmarshal reply: %v", err)
			}
			if reply.Source != tc.want {
				t.Fatalf("reply source = %q, want %q", reply.Source, tc.want)
			}
		})
	}
}

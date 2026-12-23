package journal

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

func TestModelAttemptStartedSourceValidation(t *testing.T) {
	validSources := []string{
		run.ModelProviderArk,
		run.ModelProviderOpenAI,
		run.ModelProviderOpenAIResponses,
		run.ModelSourceFake,
	}
	for _, src := range validSources {
		t.Run("accept_"+src, func(t *testing.T) {
			e := New(uuid.NewString(), "model.attempt.started", uuid.NewString(), AttemptData{
				ID:                uuid.NewString(),
				ProjectionEventID: uuid.NewString(),
				MessageID:         uuid.NewString(),
				Purpose:           "task",
				Source:            src,
			})
			if err := Validate(e); err != nil {
				t.Fatalf("expected source %q to pass journal validation, got %v", src, err)
			}
		})
	}

	for _, src := range []string{"", "anthropic", "responses"} {
		t.Run("reject_"+src, func(t *testing.T) {
			e := New(uuid.NewString(), "model.attempt.started", uuid.NewString(), AttemptData{
				ID:                uuid.NewString(),
				ProjectionEventID: uuid.NewString(),
				MessageID:         uuid.NewString(),
				Purpose:           "task",
				Source:            src,
			})
			err := Validate(e)
			if !errors.Is(err, storage.ErrSchema) {
				t.Fatalf("expected storage.ErrSchema for source %q, got %v", src, err)
			}
		})
	}
}

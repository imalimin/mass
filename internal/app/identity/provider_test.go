package identity

import (
	"errors"
	"testing"
)

func TestSupportedModelProviders(t *testing.T) {
	if !SupportedModelProvider(ModelProviderOpenAI) || !SupportedModelProvider(ModelProviderOpenAIResponses) || !SupportedModelProvider(ModelProviderArk) {
		t.Fatal("expected openai, openai-responses, and legacy ark to be supported")
	}
	if SupportedModelProvider("unsupported-provider") {
		t.Fatal("unexpected provider accepted")
	}
	got := SupportedModelProviders()
	if len(got) != 3 || got[0] != ModelProviderOpenAI || got[1] != ModelProviderOpenAIResponses || got[2] != ModelProviderArk {
		t.Fatalf("unexpected selectable providers: %v", got)
	}

	// SaveModel must reject unsupported providers with ErrCapability.
	svc := &Service{}
	_, err := svc.SaveModel(t.Context(), "actor1", "space1", "", Model{
		Name:            "bad",
		Provider:        "unsupported",
		ModelID:         "gpt-5",
		BaseURL:         "https://api.openai.com/v1",
		APIKey:          "sk-test",
		ContextWindow:   128000,
		MaxOutputTokens: 4096,
		Temperature:     0.5,
		Enabled:         true,
	})
	if !errors.Is(err, ErrCapability) {
		t.Fatalf("expected ErrCapability for unsupported provider, got %v", err)
	}
}

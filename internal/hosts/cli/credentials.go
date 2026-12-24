package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/imalimin/mass/pkg/harness"
	"github.com/imalimin/mass/pkg/harness/provider/ark"
	"github.com/imalimin/mass/pkg/harness/provider/openai"
)

// NewStaticCredentials constructs a CredentialFunc strictly from explicit CLI
// arguments (never reading environment variables) and scrubs any ambient
// credential variables from the process environment so child commands never
// observe them.
func NewStaticCredentials(apiKey, baseURL string) (harness.CredentialFunc, error) {
	apiKey = strings.TrimSpace(apiKey)
	baseURL = strings.TrimSpace(baseURL)
	_ = os.Unsetenv("MASS_API_KEY")
	_ = os.Unsetenv("MASS_BASE_URL")
	_ = os.Unsetenv("OPENAI_API_KEY")
	_ = os.Unsetenv("ARK_API_KEY")

	if apiKey == "" {
		return nil, errors.New("--api-key is required")
	}
	return func(context.Context) (string, string, error) {
		return apiKey, baseURL, nil
	}, nil
}

// ModelClientOptions configures optional provider compatibility knobs.
type ModelClientOptions struct {
	DisableEncryptedReasoning bool
	ReasoningSummary          string
}

// NewModelClient constructs the requested provider client ("openai", "openai-responses", or "ark").
func NewModelClient(providerName string, creds harness.CredentialFunc) (harness.ModelClient, error) {
	return NewModelClientWithOptions(providerName, creds, ModelClientOptions{})
}

// NewModelClientWithOptions constructs the requested provider client with optional compatibility knobs.
func NewModelClientWithOptions(providerName string, creds harness.CredentialFunc, opts ModelClientOptions) (harness.ModelClient, error) {
	summary := strings.ToLower(strings.TrimSpace(opts.ReasoningSummary))
	switch summary {
	case "", "auto", "concise", "detailed", "none", "off":
	default:
		return nil, fmt.Errorf("invalid reasoning summary %q (expected auto, concise, detailed, none, or off)", opts.ReasoningSummary)
	}
	switch strings.ToLower(strings.TrimSpace(providerName)) {
	case "", "openai":
		return &openai.Client{Credentials: creds}, nil
	case "openai-responses", "responses":
		return &openai.ResponsesClient{
			Credentials:               creds,
			DisableEncryptedReasoning: opts.DisableEncryptedReasoning,
			ReasoningSummary:          summary,
		}, nil
	case "ark":
		return &ark.Client{Credentials: creds}, nil
	default:
		return nil, fmt.Errorf("unsupported provider %q (expected openai, openai-responses, or ark)", providerName)
	}
}

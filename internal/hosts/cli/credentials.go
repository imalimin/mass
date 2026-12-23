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

// NewModelClient constructs the requested provider client ("openai", "openai-responses", or "ark").
func NewModelClient(providerName string, creds harness.CredentialFunc) (harness.ModelClient, error) {
	switch strings.ToLower(strings.TrimSpace(providerName)) {
	case "", "openai":
		return &openai.Client{Credentials: creds}, nil
	case "openai-responses", "responses":
		return &openai.ResponsesClient{Credentials: creds}, nil
	case "ark":
		return &ark.Client{Credentials: creds}, nil
	default:
		return nil, fmt.Errorf("unsupported provider %q (expected openai, openai-responses, or ark)", providerName)
	}
}

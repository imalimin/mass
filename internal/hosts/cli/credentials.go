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

// LoadAndScrubCredentials reads MASS_API_KEY and MASS_BASE_URL into memory and
// immediately unsets them from the process environment so child commands never
// observe harness credentials.
func LoadAndScrubCredentials(defaultBaseURL string) (harness.CredentialFunc, error) {
	apiKey := strings.TrimSpace(os.Getenv("MASS_API_KEY"))
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	}
	baseURL := strings.TrimSpace(os.Getenv("MASS_BASE_URL"))
	if baseURL == "" {
		baseURL = strings.TrimSpace(defaultBaseURL)
	}
	_ = os.Unsetenv("MASS_API_KEY")
	_ = os.Unsetenv("MASS_BASE_URL")
	_ = os.Unsetenv("OPENAI_API_KEY")
	_ = os.Unsetenv("ARK_API_KEY")

	if apiKey == "" {
		return nil, errors.New("MASS_API_KEY environment variable is required")
	}
	return func(context.Context) (string, string, error) {
		return apiKey, baseURL, nil
	}, nil
}

// NewModelClient constructs the requested provider client ("openai" or "ark").
func NewModelClient(providerName string, creds harness.CredentialFunc) (harness.ModelClient, error) {
	switch strings.ToLower(strings.TrimSpace(providerName)) {
	case "", "openai":
		return &openai.Client{Credentials: creds}, nil
	case "ark":
		return &ark.Client{Credentials: creds}, nil
	default:
		return nil, fmt.Errorf("unsupported provider %q (expected openai or ark)", providerName)
	}
}

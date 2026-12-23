package mass

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/pkg/harness"
	"github.com/imalimin/mass/pkg/harness/provider/ark"
	"github.com/imalimin/mass/pkg/harness/provider/openai"
)

// Credentials resolves encrypted model secrets from identity.Service (or SharedRunCredentials).
type Credentials interface {
	ResolveRunSecret(ctx context.Context, actor, space string, m run.ModelConfig) ([]byte, string, int64, error)
}

// NewCredentialFunc wraps MASS Credentials into a pure harness.CredentialFunc
// and wipes decrypted key bytes after copying.
func NewCredentialFunc(creds Credentials, s run.Snapshot, onRevision func(int64)) harness.CredentialFunc {
	return func(ctx context.Context) (string, string, error) {
		key, baseURL, revision, err := creds.ResolveRunSecret(ctx, s.ActorID, s.SpaceID, s.Definition.Model)
		if err != nil {
			return "", "", err
		}
		apiKey := string(key)
		for i := range key {
			key[i] = 0
		}
		if onRevision != nil {
			onRevision(revision)
		}
		return apiKey, baseURL, nil
	}
}

// NewModelClient constructs the appropriate provider ModelClient for providerName.
func NewModelClient(providerName string, creds harness.CredentialFunc, timeout time.Duration, base http.RoundTripper) harness.ModelClient {
	switch strings.ToLower(strings.TrimSpace(providerName)) {
	case "openai":
		return &openai.Client{
			Credentials: creds,
			Base:        base,
			Timeout:     timeout,
		}
	case "openai-responses", "responses":
		return &openai.ResponsesClient{
			Credentials: creds,
			Base:        base,
			Timeout:     timeout,
		}
	default:
		return &ark.Client{
			Credentials: creds,
			Base:        base,
			Timeout:     timeout,
		}
	}
}

package run

const (
	ModelProviderOpenAI          = "openai"
	ModelProviderOpenAIResponses = "openai-responses"
	ModelProviderArk             = "ark"
	ModelSourceFake              = "fake"
)

// SupportedModelProviders returns the configurable model provider identifiers.
func SupportedModelProviders() []string {
	return []string{ModelProviderOpenAI, ModelProviderOpenAIResponses, ModelProviderArk}
}

// ValidModelProvider reports whether provider is a supported configurable model provider.
func ValidModelProvider(provider string) bool {
	return provider == ModelProviderOpenAI || provider == ModelProviderOpenAIResponses || provider == ModelProviderArk
}

// ValidModelSource reports whether source is a valid runtime model attempt source.
func ValidModelSource(source string) bool {
	return ValidModelProvider(source) || source == ModelSourceFake
}

// NormalizeModelSource returns src if it is a valid model source, otherwise
// fallback if valid, otherwise ModelProviderArk.
func NormalizeModelSource(src, fallback string) string {
	if ValidModelSource(src) {
		return src
	}
	if ValidModelSource(fallback) {
		return fallback
	}
	return ModelProviderArk
}

// ModelFailure contains only bounded public diagnostics, never provider text or
// authorization headers. Retrying is an explicit platform policy decision.
type ModelFailure struct {
	Code      string
	Status    int
	Retryable bool
}

func (e *ModelFailure) Error() string { return e.Code }

type ModelObservation struct {
	DurationMS   int64  `json:"duration_ms"`
	FirstTokenMS *int64 `json:"first_token_ms"`
	HTTPStatus   int    `json:"http_status"`
	Component    string `json:"component"`
}

// ModelTrace is the merged provider output retained for diagnostics during a run.
type ModelTrace struct {
	ProviderRequestID string
	Reasoning         *string
	ToolCalls         []NativeToolCall
	UsagePresent      bool
	ReasoningTokens   *int64
}

type NativeToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Function NativeFunctionCall `json:"function"`
}

type NativeFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

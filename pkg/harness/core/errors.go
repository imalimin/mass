package core

import "errors"

var (
	ErrState              = errors.New("run_state_conflict")
	ErrCancelled          = errors.New("run_cancelled")
	ErrBudget             = errors.New("budget_exceeded")
	ErrOverflow           = errors.New("context_overflow")
	ErrUnavailable        = errors.New("runtime_unavailable")
	ErrProtocol           = errors.New("model_protocol_error")
	ErrOutputTruncated    = errors.New("model_output_truncated")
	ErrUnknownEffect      = errors.New("tool_effect_unknown")
	ErrCodeTimeout        = errors.New("code_timeout")
	ErrNetworkTimeout     = errors.New("network_timeout")
	ErrTool               = errors.New("unsupported_tool")
	ErrInvalid            = errors.New("invalid_input")
	ErrIntegrity          = errors.New("integrity_error")
	ErrConflict           = errors.New("conflict")
	ErrWorkspace          = errors.New("workspace_error")
	ErrVisionUnsupported  = errors.New("model_vision_unsupported")
	ErrSpillUnsupported   = errors.New("spill_unsupported")
	ErrBlobNotFound       = errors.New("blob_not_found")
	ErrVerificationFailed = errors.New("verification_failed")
	ErrIsDirectory        = errors.New("is_directory")
	ErrNotRegularFile     = errors.New("not_regular_file")
	ErrFileTooLarge       = errors.New("file_too_large")
)

// ModelFailure carries bounded public diagnostics for model HTTP failures.
// Retryability is an explicit provider/policy decision.
type ModelFailure struct {
	Code      string
	Status    int
	Retryable bool
}

func (e *ModelFailure) Error() string { return e.Code }

// ToolError represents a structured tool execution failure with known side-effect semantics.
type ToolError struct {
	Code   string
	Effect string
	Detail string
}

func (e *ToolError) Error() string { return e.Code }

// ToolFailure constructs a ToolError with code and side-effect classification ("none", "committed", "unknown").
func ToolFailure(code, effect string) error {
	return &ToolError{Code: code, Effect: effect}
}

// ToolFailureDetail constructs a ToolError with an additional diagnostic detail message.
func ToolFailureDetail(code, effect, detail string) error {
	return &ToolError{Code: code, Effect: effect, Detail: detail}
}

// WaitingInputError suspends the active Run so a host can gather user input
// and later resume Engine.Run with StepsCompleted and the answered ToolOutcome.
type WaitingInputError struct {
	Interaction PendingInteraction
}

func (e *WaitingInputError) Error() string { return "waiting_input" }

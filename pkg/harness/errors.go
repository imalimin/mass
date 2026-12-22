package harness

import "github.com/imalimin/mass/pkg/harness/core"

var (
	ErrState              = core.ErrState
	ErrCancelled          = core.ErrCancelled
	ErrBudget             = core.ErrBudget
	ErrOverflow           = core.ErrOverflow
	ErrUnavailable        = core.ErrUnavailable
	ErrProtocol           = core.ErrProtocol
	ErrOutputTruncated    = core.ErrOutputTruncated
	ErrUnknownEffect      = core.ErrUnknownEffect
	ErrCodeTimeout        = core.ErrCodeTimeout
	ErrNetworkTimeout     = core.ErrNetworkTimeout
	ErrTool               = core.ErrTool
	ErrInvalid            = core.ErrInvalid
	ErrIntegrity          = core.ErrIntegrity
	ErrConflict           = core.ErrConflict
	ErrWorkspace          = core.ErrWorkspace
	ErrVisionUnsupported  = core.ErrVisionUnsupported
	ErrSpillUnsupported   = core.ErrSpillUnsupported
	ErrBlobNotFound       = core.ErrBlobNotFound
	ErrVerificationFailed = core.ErrVerificationFailed
	ErrIsDirectory        = core.ErrIsDirectory
	ErrNotRegularFile     = core.ErrNotRegularFile
	ErrFileTooLarge       = core.ErrFileTooLarge

	ToolFailure       = core.ToolFailure
	ToolFailureDetail = core.ToolFailureDetail
)

type (
	ModelFailure      = core.ModelFailure
	ToolError         = core.ToolError
	WaitingInputError = core.WaitingInputError
)

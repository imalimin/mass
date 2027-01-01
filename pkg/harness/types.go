// Package harness exposes the pure, business-agnostic Agent execution kernel.
// All host integrations (MASS SaaS, Android, Harbor/CLI) depend unidirectionally
// on this package and implement its 5 Port interfaces.
package harness

import "github.com/imalimin/mass/pkg/harness/core"

const (
	MaxToolCallsPerStep             = core.MaxToolCallsPerStep
	MaxProtocolToolCallsPerStep     = core.MaxProtocolToolCallsPerStep
	ToolResultExcerptBytes          = core.ToolResultExcerptBytes
	DefaultToolContextExcerptBytes  = core.DefaultToolContextExcerptBytes
	DefaultToolInlineBytes          = core.DefaultToolInlineBytes
	DefaultToolStderrReserveBytes   = core.DefaultToolStderrReserveBytes
	DefaultToolMaxSpillBytes        = core.DefaultToolMaxSpillBytes
	ToolOutputDirName               = core.ToolOutputDirName
	SessionDirEnv                   = core.SessionDirEnv
	SkillsDirEnv                    = core.SkillsDirEnv
	SkillDocumentPath               = core.SkillDocumentPath
	DefaultSubagentMaxSummaryTokens = core.DefaultSubagentMaxSummaryTokens
	DefaultSubagentMaxSteps         = core.DefaultSubagentMaxSteps
	DefaultSubagentMaxOutputTokens  = core.DefaultSubagentMaxOutputTokens
	DefaultEmergencyTargetPercent   = core.DefaultEmergencyTargetPercent
	DefaultPreviewBytes             = core.DefaultPreviewBytes
	DefaultUnrangedReadBytes        = core.DefaultUnrangedReadBytes
	DefaultOutlineMaxScanBytes      = core.DefaultOutlineMaxScanBytes
	DefaultCgroupMemoryRatio        = core.DefaultCgroupMemoryRatio
	DefaultBenchMemoryLimitBytes    = core.DefaultBenchMemoryLimitBytes

	CommandTool        = core.CommandTool
	ReadFileTool       = core.ReadFileTool
	WriteFileTool      = core.WriteFileTool
	EditFileTool       = core.EditFileTool
	GlobTool           = core.GlobTool
	GrepTool           = core.GrepTool
	CompactContextTool = core.CompactContextTool
	SubagentTool       = core.SubagentTool

	CompactOlderTurns  = core.CompactOlderTurns
	CompactRecentSteps = core.CompactRecentSteps
	CompactAllPrior    = core.CompactAllPrior
	EmergencyOverflow  = core.EmergencyOverflow

	SubagentModeReadOnly          = core.SubagentModeReadOnly
	SubagentModeWorkspace         = core.SubagentModeWorkspace
	CompressionSummary            = core.CompressionSummary
	ReasoningPolicyCrossTurnStrip = core.ReasoningPolicyCrossTurnStrip
	ReasoningPolicyPreserveAll    = core.ReasoningPolicyPreserveAll
	DefaultReasoningPolicy        = core.DefaultReasoningPolicy

	MaxImageBytes        = core.MaxImageBytes
	MaxImageUploadBytes  = core.MaxImageUploadBytes
	MaxImageDecodePixels = core.MaxImageDecodePixels
	MaxImagesPerTurn     = core.MaxImagesPerTurn
	DefaultMaxToolImages = core.DefaultMaxToolImages
	MaxImageDimension    = core.MaxImageDimension
	ImageDirName         = core.ImageDirName
)

type (
	ModelConfig          = core.ModelConfig
	BudgetConfig         = core.BudgetConfig
	SkillResourceMeta    = core.SkillResourceMeta
	SkillMeta            = core.SkillMeta
	SubagentSpec         = core.SubagentSpec
	ToolCapabilities     = core.ToolCapabilities
	ToolSpec             = core.ToolSpec
	UserInput            = core.UserInput
	AttachmentMeta       = core.AttachmentMeta
	RunRequest           = core.RunRequest
	BlobMeta             = core.BlobMeta
	BlobRef              = core.BlobRef
	ImagePart            = core.ImagePart
	ContentPart          = core.ContentPart
	ToolCall             = core.ToolCall
	Message              = core.Message
	Usage                = core.Usage
	ModelObservation     = core.ModelObservation
	NativeFunctionCall   = core.NativeFunctionCall
	NativeToolCall       = core.NativeToolCall
	ModelTrace           = core.ModelTrace
	TextDelta            = core.TextDelta
	ImageLoader          = core.ImageLoader
	ModelRequest         = core.ModelRequest
	ModelReply           = core.ModelReply
	SpilledOutput        = core.SpilledOutput
	ToolResult           = core.ToolResult
	ContextBlock         = core.ContextBlock
	CompactRequest       = core.CompactRequest
	ContextSummary       = core.ContextSummary
	ProjectionMeta       = core.ProjectionMeta
	PreparedContext      = core.PreparedContext
	RecordKind           = core.RecordKind
	Record               = core.Record
	UserTurnRecord       = core.UserTurnRecord
	AssistantStepRecord  = core.AssistantStepRecord
	ToolOutcomeRecord    = core.ToolOutcomeRecord
	ContextSummaryRecord = core.ContextSummaryRecord
	SystemNoticeRecord   = core.SystemNoticeRecord
	SubagentTurn         = core.SubagentTurn
	SubagentHistory      = core.SubagentHistory
	SubagentOutput       = core.SubagentOutput
	SubagentProgress     = core.SubagentProgress
	QuestionOption       = core.QuestionOption
	Question             = core.Question
	PendingInteraction   = core.PendingInteraction
	Outcome              = core.Outcome
	EventKind            = core.EventKind
	Event                = core.Event
	GateAuditRecord      = core.GateAuditRecord
	Range                = core.Range
	ReadFileReq          = core.ReadFileReq
	ReadFileResp         = core.ReadFileResp
	WriteFileReq         = core.WriteFileReq
	WriteFileResp        = core.WriteFileResp
	EditSpec             = core.EditSpec
	EditFileReq          = core.EditFileReq
	EditFileResp         = core.EditFileResp
	GlobReq              = core.GlobReq
	GlobResp             = core.GlobResp
	GrepMatch            = core.GrepMatch
	GrepReq              = core.GrepReq
	GrepResp             = core.GrepResp
	ExecReq              = core.ExecReq
	ExecResp             = core.ExecResp
	SpillReq             = core.SpillReq
	ToolLimitRejection   = core.ToolLimitRejection
	RangeOptions         = core.RangeOptions
	RangeResult          = core.RangeResult
	StreamGrepOptions    = core.StreamGrepOptions
	StreamGrepResult     = core.StreamGrepResult
	MemoryLimitResult    = core.MemoryLimitResult
)

const (
	RecordUserTurn       = core.RecordUserTurn
	RecordAssistantStep  = core.RecordAssistantStep
	RecordToolOutcome    = core.RecordToolOutcome
	RecordContextSummary = core.RecordContextSummary
	RecordSystemNotice   = core.RecordSystemNotice

	EventContextProjected      = core.EventContextProjected
	EventContextCompacted      = core.EventContextCompacted
	EventContextEmergency      = core.EventContextEmergency
	EventModelAttemptStarted   = core.EventModelAttemptStarted
	EventModelTextDelta        = core.EventModelTextDelta
	EventModelAttemptCompleted = core.EventModelAttemptCompleted
	EventModelAttemptFailed    = core.EventModelAttemptFailed
	EventToolStarted           = core.EventToolStarted
	EventToolCompleted         = core.EventToolCompleted
	EventToolWaitingInput      = core.EventToolWaitingInput
	EventSubagentProgress      = core.EventSubagentProgress
	EventSubagentFinished      = core.EventSubagentFinished
	EventGateAction            = core.EventGateAction
	EventDiagnostic            = core.EventDiagnostic
)

var (
	Digest                      = core.Digest
	SubagentResultExcerptBytes  = core.SubagentResultExcerptBytes
	ValidRelativeToolOutputPath = core.ValidRelativeToolOutputPath
	ValidRelativeImagePath      = core.ValidRelativeImagePath
	FormatPlatformInstructions  = core.FormatPlatformInstructions
	SkillMountNames             = core.SkillMountNames
	SummaryCoverage             = core.SummaryCoverage
	NormalizeImageMediaType     = core.NormalizeImageMediaType
	IsImageMediaType            = core.IsImageMediaType
	SniffImageMediaType         = core.SniffImageMediaType
	InspectImage                = core.InspectImage
	PrepareImage                = core.PrepareImage
	TruncateUTF8Prefix          = core.TruncateUTF8Prefix
	TruncateUTF8Suffix          = core.TruncateUTF8Suffix
	FormatHeadTailPreview       = core.FormatHeadTailPreview
	WithRejectCompact           = core.WithRejectCompact
	RejectCompact               = core.RejectCompact
	WithRejectToolLimit         = core.WithRejectToolLimit
	RejectToolLimit             = core.RejectToolLimit
	WithRejectSuspend           = core.WithRejectSuspend
	RejectSuspend               = core.RejectSuspend
	OpenRegularFile             = core.OpenRegularFile
	ReadRegularFileBounded      = core.ReadRegularFileBounded
	ReadRangeFromReader         = core.ReadRangeFromReader
	ReadRangeBytes              = core.ReadRangeBytes
	IsMarkdownPath              = core.IsMarkdownPath
	ExtractMarkdownOutline      = core.ExtractMarkdownOutline
	StreamGrepReader            = core.StreamGrepReader
	TruncateUTF8Line            = core.TruncateUTF8Line
	ApplyMemoryLimit            = core.ApplyMemoryLimit
	ParseByteSize               = core.ParseByteSize
)

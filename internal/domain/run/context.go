package run

import "github.com/imalimin/mass/internal/domain/storage"

// ContextBlock binds each model-visible block to immutable facts. Indices are
// half-open message offsets; tool groups always occupy a single block.
type ContextBlock struct {
	Start    int           `json:"start"`
	End      int           `json:"end"`
	EventIDs []string      `json:"event_ids"`
	Refs     []storage.Ref `json:"content_refs"`
	Digest   string        `json:"digest"`
	Reason   string        `json:"reason"`
	RunID    string        `json:"run_id,omitempty"`
	Sequence int64         `json:"sequence,string"`
}

const (
	CompactOlderTurns             = "older_turns"
	CompactRecentSteps            = "up_to_recent_steps"
	CompactAllPrior               = "all_prior"
	EmergencyOverflow             = "emergency_overflow"
	DefaultEmergencyTargetPercent = 80
	ReasoningPolicyCrossTurnStrip = "cross_turn_strip"
	ReasoningPolicyPreserveAll    = "preserve_all"
	DefaultReasoningPolicy        = ReasoningPolicyCrossTurnStrip
)

type CompactRequest struct {
	Scope           string
	Summary         string
	KeepRecentTurns int
	KeepRecentSteps int
}

type ContextSummary struct {
	Scope           string         `json:"scope"`
	CallID          string         `json:"call_id,omitempty"`
	ArchivePath     string         `json:"archive_path,omitempty"`
	ArchiveSHA256   string         `json:"archive_sha256,omitempty"`
	ArchiveBytes    int64          `json:"archive_bytes,omitempty"`
	Text            string         `json:"text"`
	SourceEventIDs  []string       `json:"source_event_ids"`
	Blocks          []ContextBlock `json:"ordered_source_blocks"`
	PreviousRef     *storage.Ref   `json:"previous_summary_ref,omitempty"`
	Through         int64          `json:"coverage_through,string"`
	ResponseEventID string         `json:"response_event_id,omitempty"`
	ProjectionID    string         `json:"projection_id"`
	Policy          string         `json:"policy"`
}

// SummaryCoverage excludes the prior summary event, whose sources are
// covered by PreviousRef. Block sequences belong to the original journal.
func SummaryCoverage(blocks []ContextBlock) ([]string, int64) {
	sourceIDs := []string{}
	var coverage int64
	for _, b := range blocks {
		if b.Reason != "saved_summary" {
			sourceIDs = append(sourceIDs, b.EventIDs...)
		}
		coverage = max(coverage, b.Sequence)
	}
	return sourceIDs, coverage
}

type ContextOmission struct {
	EventID string `json:"event_id"`
	Reason  string `json:"reason"`
}

// ContextRange preserves verified audit coverage without one ID per wire chunk.
// Digest folds the ordered immutable event digests; the raw Journal is retained.
type ContextRange struct {
	From    int64  `json:"from_sequence,string"`
	Through int64  `json:"through_sequence,string"`
	Digest  string `json:"digest"`
	Reason  string `json:"reason"`
}

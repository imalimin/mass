package sessionlog

import (
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

// SummaryReplay tracks the latest summary in one conversation. Reconstructed
// journal sequences can differ from the original, changing the content hash.
type SummaryReplay struct {
	Ref     *storage.Ref
	Through int64
}

func (r SummaryReplay) Align(p *run.Prepared) {
	if p == nil || p.Spec.SummaryRef == nil || r.Ref == nil || p.Spec.SummaryRef.ObjectID != r.Ref.ObjectID {
		return
	}
	p.Spec.SummaryRef = r.Ref
	p.Spec.SummaryThrough = r.Through
}

func (r SummaryReplay) Rebase(summary *run.ContextSummary, sequences map[string]int64) error {
	var coverage int64
	for _, id := range summary.SourceEventIDs {
		seq, ok := sequences[id]
		if !ok {
			return storage.ErrIntegrity
		}
		coverage = max(coverage, seq)
	}
	if coverage <= r.Through {
		return storage.ErrIntegrity
	}
	summary.Through = coverage
	if summary.PreviousRef != nil && r.Ref != nil && summary.PreviousRef.ObjectID == r.Ref.ObjectID {
		summary.PreviousRef = r.Ref
	}
	return nil
}

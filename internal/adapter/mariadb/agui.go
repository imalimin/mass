package mariadb

import (
	"context"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/transport/agui"
)

func (s *Store) LoadStream(ctx context.Context, actor, space, id string) (agui.Checkpoint, error) {
	var sessionID string
	err := s.scopedRead(ctx, actor, space, false, func(q sqlQuerier) error {
		return q.QueryRowContext(ctx, "SELECT session_id FROM runs WHERE space_id=? AND id=? AND snapshot IS NOT NULL", space, id).Scan(&sessionID)
	})
	if err != nil {
		return agui.Checkpoint{}, err
	}
	cp := s.LiveUI.Checkpoint(space + "/" + id)
	if cp.SessionID == "" {
		cp.SessionID, cp.Profile, cp.Mapper, cp.Parser = sessionID, agui.Profile, 1, 1
	}
	return cp, nil
}

func (s *Store) CommitStream(_ context.Context, _, space, id string, old, next agui.Checkpoint, frames []agui.Frame) error {
	if !s.LiveUI.Commit(space+"/"+id, old, next, frames) {
		return run.ErrState
	}
	return nil
}

func (s *Store) ReadFrames(ctx context.Context, actor, space, id string, after int64, limit int) ([]agui.Frame, bool, error) {
	if after < 0 || limit < 1 || limit > 100 {
		return nil, false, run.ErrCursor
	}
	ui := &agui.Projector{Repo: s, Live: s.LiveUI, ResponseText: s.UIResponseText, ToolState: s.UIToolState}
	if _, err := ui.CatchUp(ctx, actor, space, id); err != nil {
		return nil, false, err
	}
	frames, closed, ok := s.LiveUI.Frames(space+"/"+id, after, limit)
	if !ok {
		return nil, false, run.ErrCursor
	}
	return frames, closed, nil
}

func (s *Store) OpenAuthorizedStream(ctx context.Context, actor, space, id string) (agui.Repository, error) {
	cp, err := s.LoadStream(ctx, actor, space, id)
	if err != nil {
		return nil, err
	}
	return authorizedMariaStreamRepo{s: s, session: cp.SessionID}, nil
}

func (s *Store) ReadAuthorizedFrames(ctx context.Context, actor, space, session, id string, after int64, limit int) ([]agui.Frame, bool, error) {
	if after < 0 || limit < 1 || limit > 100 {
		return nil, false, run.ErrCursor
	}
	repo := authorizedMariaStreamRepo{s: s, session: session}
	ui := &agui.Projector{Repo: repo, Live: s.LiveUI, ResponseText: s.UIResponseText, ToolState: s.UIToolState}
	if _, err := ui.CatchUp(ctx, actor, space, id); err != nil {
		return nil, false, err
	}
	frames, closed, ok := s.LiveUI.Frames(space+"/"+id, after, limit)
	if !ok {
		return nil, false, run.ErrCursor
	}
	return frames, closed, nil
}

type authorizedMariaStreamRepo struct {
	s       *Store
	session string
}

func (w authorizedMariaStreamRepo) LoadStream(_ context.Context, _, space, id string) (agui.Checkpoint, error) {
	cp := w.s.LiveUI.Checkpoint(space + "/" + id)
	if cp.SessionID == "" {
		cp.SessionID, cp.Profile, cp.Mapper, cp.Parser = w.session, agui.Profile, 1, 1
	}
	return cp, nil
}

func (w authorizedMariaStreamRepo) CommitStream(ctx context.Context, actor, space, id string, old, next agui.Checkpoint, frames []agui.Frame) error {
	return w.s.CommitStream(ctx, actor, space, id, old, next, frames)
}

func (w authorizedMariaStreamRepo) ReadEvents(ctx context.Context, _, space, session string, after int64, through *int64, limit int) (journal.Page, error) {
	var page journal.Page
	var last int64
	if err := w.s.DB.QueryRowContext(ctx, "SELECT last_sequence FROM sessions WHERE space_id=? AND id=?", space, session).Scan(&last); err != nil {
		return page, dbError(err)
	}
	page.Through = last
	if through != nil {
		if *through > last {
			return page, storage.ErrInvalid
		}
		page.Through = *through
	}
	if after > page.Through {
		return page, storage.ErrInvalid
	}
	events, err := readEvents(ctx, w.s.DB, space, session, after, page.Through, limit+1)
	if err != nil {
		return page, dbError(err)
	}
	page.HasMore = len(events) > limit
	if page.HasMore {
		events = events[:limit]
	}
	page.Events = events
	page.Next = after
	if len(events) > 0 {
		page.Next = events[len(events)-1].Sequence
	}
	return page, nil
}

func (w authorizedMariaStreamRepo) ReadRunEvents(ctx context.Context, _, space, session, runID string, after int64, through *int64, limit int) (journal.Page, error) {
	var page journal.Page
	var last int64
	if err := w.s.DB.QueryRowContext(ctx, "SELECT last_sequence FROM sessions WHERE space_id=? AND id=?", space, session).Scan(&last); err != nil {
		return page, dbError(err)
	}
	page.Through = last
	if through != nil {
		page.Through = *through
	}
	if after < 0 || page.Through < after || page.Through > last || limit < 1 || limit > 100 {
		return page, storage.ErrInvalid
	}
	items, err := readEvents(ctx, w.s.DB, space, session, after, page.Through, limit+1, runID)
	if err != nil {
		return page, dbError(err)
	}
	page.HasMore = len(items) > limit
	if page.HasMore {
		items = items[:limit]
	}
	page.Events = items
	page.Next = after
	if len(items) > 0 {
		page.Next = items[len(items)-1].Sequence
	}
	return page, nil
}

func (w authorizedMariaStreamRepo) ReadFrames(ctx context.Context, actor, space, id string, after int64, limit int) ([]agui.Frame, bool, error) {
	return w.s.ReadAuthorizedFrames(ctx, actor, space, w.session, id, after, limit)
}

func (s *Store) UIResponseText(ctx context.Context, actor, space, contentID string) (string, error) {
	if s.UIContent == nil {
		return "", nil
	}
	var reply run.Reply
	err := resource.ReadJSON(ctx, s.UIContent, actor, space, contentID, 12<<20, &reply)
	return reply.Message.Content, err
}

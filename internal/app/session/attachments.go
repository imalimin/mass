package session

import (
	"bytes"
	"context"
	"io"
	"mime"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

func (s *Service) UploadAttachment(ctx context.Context, actor, space, session, name, media string, source io.Reader) (run.Attachment, error) {
	if len(name) < 1 || len(name) > 200 || !utf8.ValidString(name) || strings.ContainsAny(name, "/\\\r\n\x00") {
		return run.Attachment{}, identity.ErrInvalid
	}
	if _, _, err := mime.ParseMediaType(media); err != nil || len(media) > 128 {
		return run.Attachment{}, identity.ErrInvalid
	}
	isImage := run.HasImageMediaPrefix(media)
	var canonicalMedia, ext string
	if isImage {
		var ok bool
		canonicalMedia, ext, ok = run.NormalizeImageMediaType(media)
		if !ok {
			return run.Attachment{}, identity.ErrInvalid
		}
	}
	if _, err := s.Repo.RuntimeSession(ctx, actor, space, session); err != nil {
		return run.Attachment{}, err
	}
	maxBytes := int64(8 << 20)
	if isImage {
		maxBytes = run.MaxImageUploadBytes
	}
	raw, err := io.ReadAll(io.LimitReader(source, maxBytes+1))
	if err != nil || int64(len(raw)) > maxBytes {
		return run.Attachment{}, identity.ErrInvalid
	}
	var width, height int
	var relPath string
	objectID := uuid.NewString()
	var o storage.Object
	if isImage {
		var prepared []byte
		prepared, media, ext, width, height, err = run.PrepareImage(raw, canonicalMedia)
		if err != nil {
			return run.Attachment{}, identity.ErrInvalid
		}
		raw = prepared
		if s.Content.Inline != nil {
			relPath = path.Join(run.ImageDirName, objectID+ext)
			key := path.Join(s.Content.Prefix, space, "sessions", session, relPath)
			o, err = s.Content.PutAt(ctx, actor, space, objectID, "attachment", media, key, bytes.NewReader(raw))
		} else {
			o, err = s.Content.Put(ctx, actor, space, objectID, "attachment", media, bytes.NewReader(raw))
		}
	} else {
		o, err = s.Content.Put(ctx, actor, space, objectID, "attachment", media, bytes.NewReader(raw))
	}
	if err != nil {
		return run.Attachment{}, err
	}
	a := run.Attachment{
		ID:        uuid.NewString(),
		SessionID: session,
		Name:      name,
		MediaType: media,
		Size:      o.Size,
		Path:      relPath,
		Width:     width,
		Height:    height,
		Ref:       Ref(o, "attachment"),
	}
	return a, s.Repo.RegisterAttachment(ctx, actor, space, a)
}

package evaluation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

var ErrImageFetch = errors.New("image_fetch_failed")

type Image struct {
	URL       string `json:"url"`
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Size      int64  `json:"size"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	SHA256    string `json:"sha256"`
}

func ImagePath(space, filename string) string {
	return "/api/v1/spaces/" + space + "/evaluation/images/" + filename
}

func ImageObjectKey(prefix, space, filename string) string {
	return path.Join(prefix, space, "evaluation", run.ImageDirName, filename)
}

func ValidImageFilename(filename string) (mediaType string, ok bool) {
	if filename == "" || len(filename) > 64 || strings.ContainsAny(filename, "/\\\r\n\x00") {
		return "", false
	}
	dot := strings.LastIndexByte(filename, '.')
	if dot <= 0 || dot == len(filename)-1 {
		return "", false
	}
	if !storage.ValidID(filename[:dot]) {
		return "", false
	}
	switch filename[dot:] {
	case ".jpg":
		return "image/jpeg", true
	case ".png":
		return "image/png", true
	case ".webp":
		return "image/webp", true
	case ".gif":
		return "image/gif", true
	default:
		return "", false
	}
}

func ParseSpaceImageURL(rawURL string) (space, filename, mediaType string, ok bool) {
	rest, found := strings.CutPrefix(rawURL, "/api/v1/spaces/")
	if !found {
		return "", "", "", false
	}
	space, tail, found := strings.Cut(rest, "/evaluation/images/")
	if !found || !storage.ValidShortID(space) {
		return "", "", "", false
	}
	mediaType, ok = ValidImageFilename(tail)
	if !ok {
		return "", "", "", false
	}
	return space, tail, mediaType, true
}

func ValidateImageURL(space, rawURL string) bool {
	imgSpace, _, _, ok := ParseSpaceImageURL(rawURL)
	if !ok {
		return false
	}
	return space == "" || imgSpace == space
}

func (s *Service) UploadImage(ctx context.Context, actor, space, name, media string, source io.Reader) (Image, error) {
	if !storage.ValidShortID(space) {
		return Image{}, identity.ErrInvalid
	}
	if len(name) < 1 || len(name) > 200 || !utf8.ValidString(name) || strings.ContainsAny(name, "/\\\r\n\x00") {
		return Image{}, identity.ErrInvalid
	}
	canonicalMedia, _, ok := run.NormalizeImageMediaType(media)
	if !ok {
		return Image{}, identity.ErrInvalid
	}
	if s.Blobs == nil || s.CheckAccess == nil {
		return Image{}, run.ErrUnavailable
	}
	if err := s.CheckAccess(ctx, actor, space, false); err != nil {
		return Image{}, err
	}
	raw, err := io.ReadAll(io.LimitReader(source, run.MaxImageUploadBytes+1))
	if err != nil || len(raw) == 0 || int64(len(raw)) > run.MaxImageUploadBytes {
		return Image{}, identity.ErrInvalid
	}
	prepared, outMedia, outExt, width, height, err := run.PrepareImage(raw, canonicalMedia)
	if err != nil {
		return Image{}, identity.ErrInvalid
	}
	sum := sha256.Sum256(prepared)
	digest := hex.EncodeToString(sum[:])
	filename := uuid.NewString() + outExt
	key := ImageObjectKey(s.Prefix, space, filename)
	if _, err := s.Blobs.PutNew(ctx, key, bytes.NewReader(prepared), int64(len(prepared)), outMedia); err != nil {
		return Image{}, err
	}
	verified, err := s.Blobs.Open(ctx, key, "")
	if err != nil {
		return Image{}, err
	}
	hash := sha256.New()
	n, copyErr := io.Copy(hash, io.LimitReader(verified, int64(len(prepared))+1))
	closeErr := verified.Close()
	if copyErr != nil || closeErr != nil || n != int64(len(prepared)) || hex.EncodeToString(hash.Sum(nil)) != digest {
		return Image{}, storage.ErrIntegrity
	}
	return Image{
		URL:       ImagePath(space, filename),
		Name:      name,
		MediaType: outMedia,
		Size:      int64(len(prepared)),
		Width:     width,
		Height:    height,
		SHA256:    digest,
	}, nil
}

func (s *Service) OpenImage(ctx context.Context, actor, space, filename string) (io.ReadCloser, string, error) {
	if !storage.ValidShortID(space) {
		return nil, "", identity.ErrInvalid
	}
	mediaType, ok := ValidImageFilename(filename)
	if !ok {
		return nil, "", identity.ErrInvalid
	}
	if s.Blobs == nil || s.CheckAccess == nil {
		return nil, "", run.ErrUnavailable
	}
	if err := s.CheckAccess(ctx, actor, space, false); err != nil {
		return nil, "", err
	}
	r, err := s.Blobs.Open(ctx, ImageObjectKey(s.Prefix, space, filename), "")
	if errors.Is(err, storage.ErrBlobNotFound) {
		return nil, "", identity.ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	return r, mediaType, nil
}

func (s *Service) loadTurnImage(ctx context.Context, space, rawURL string) (name, mediaType string, data []byte, err error) {
	imgSpace, filename, _, ok := ParseSpaceImageURL(rawURL)
	if !ok || imgSpace != space {
		return "", "", nil, ErrImageFetch
	}
	if s.Blobs == nil {
		return "", "", nil, ErrImageFetch
	}
	r, err := s.Blobs.Open(ctx, ImageObjectKey(s.Prefix, space, filename), "")
	if errors.Is(err, storage.ErrBlobNotFound) {
		return "", "", nil, ErrImageFetch
	}
	if err != nil {
		return "", "", nil, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(r, run.MaxImageUploadBytes+1))
	closeErr := r.Close()
	if readErr != nil {
		return "", "", nil, readErr
	}
	if closeErr != nil {
		return "", "", nil, closeErr
	}
	if len(raw) == 0 || int64(len(raw)) > run.MaxImageUploadBytes {
		return "", "", nil, ErrImageFetch
	}
	detected, _, _, _, inspectErr := run.InspectImageWithLimit(raw, run.MaxImageUploadBytes)
	if inspectErr != nil {
		return "", "", nil, ErrImageFetch
	}
	return filename, detected, raw, nil
}

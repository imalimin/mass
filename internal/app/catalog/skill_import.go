package catalog

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"os"
	"path"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
)

var ErrSkillDocumentMissing = errors.New("skill_document_missing")
var skillImportSeparator = regexp.MustCompile(`[^a-z0-9_-]+`)

type importedSkillArchive struct {
	file    *os.File
	entries map[string]*zip.File
	doc     Document
}

func (a *importedSkillArchive) Close() {
	if a == nil || a.file == nil {
		return
	}
	name := a.file.Name()
	_ = a.file.Close()
	_ = os.Remove(name)
}

func parseImportedSkillArchive(ctx context.Context, source io.Reader, maxBytes int64, packageID string) (*importedSkillArchive, error) {
	input, err := os.CreateTemp("", "mass-skill-import-*")
	if err != nil {
		return nil, err
	}
	cleanup := func() {
		name := input.Name()
		_ = input.Close()
		_ = os.Remove(name)
	}
	size, err := io.Copy(input, io.LimitReader(storage.ContextReader{Context: ctx, Reader: source}, maxBytes+1))
	if err != nil {
		cleanup()
		return nil, err
	}
	if size > maxBytes {
		cleanup()
		return nil, ErrConfig
	}
	z, err := zip.NewReader(input, size)
	// Some ZIP writers prefix archive-relative paths with "./". The importer
	// validates each normalized entry before using it.
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		cleanup()
		return nil, ErrConfig
	}
	var document *zip.File
	for _, entry := range z.File {
		if isIgnoredSkillImportPath(entry.Name) {
			continue
		}
		if strings.TrimPrefix(entry.Name, "./") == resource.SkillDocumentPath && entry.Mode().IsRegular() {
			if document != nil {
				cleanup()
				return nil, ErrConfig
			}
			document = entry
		}
	}
	if document == nil {
		cleanup()
		return nil, ErrSkillDocumentMissing
	}
	entries := map[string]*zip.File{}
	var directories []string
	for _, entry := range z.File {
		if entry == document || isIgnoredSkillImportPath(entry.Name) {
			continue
		}
		name := strings.TrimPrefix(entry.Name, "./")
		mode := entry.Mode()
		if mode.IsDir() && name == "" {
			continue
		}
		name = strings.TrimSuffix(name, "/")
		if !resource.ValidSkillPath(name) {
			cleanup()
			return nil, ErrConfig
		}
		switch {
		case mode.IsDir():
			directories = append(directories, name)
		case mode.IsRegular():
			if entries[name] != nil {
				cleanup()
				return nil, ErrConfig
			}
			entries[name] = entry
		default:
			cleanup()
			return nil, ErrConfig
		}
		if len(entries) > maxSkillEntries || len(directories) > maxSkillEntries {
			cleanup()
			return nil, ErrConfig
		}
	}
	markdown, err := readImportedSkillEntry(ctx, document, MaxDocument)
	if err != nil {
		cleanup()
		return nil, err
	}
	doc := Document{Markdown: string(markdown), Assets: make([]Asset, 0, len(entries)), Directories: directories}
	for _, entry := range z.File {
		name := strings.TrimPrefix(entry.Name, "./")
		if entries[name] != entry {
			continue
		}
		data, err := readImportedSkillEntry(ctx, entry, MaxResource)
		if err != nil {
			cleanup()
			return nil, err
		}
		media := mime.TypeByExtension(strings.ToLower(path.Ext(name)))
		if media == "" {
			media = "application/octet-stream"
		}
		sum := sha256.Sum256(data)
		doc.Assets = append(doc.Assets, Asset{Path: name, ObjectID: packageID, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)), MediaType: media})
	}
	return &importedSkillArchive{file: input, entries: entries, doc: doc}, nil
}

func (s *Service) ImportSkill(ctx context.Context, actor, space, filename string, source io.Reader) (Draft, error) {
	packageID := uuid.NewString()
	archive, err := parseImportedSkillArchive(ctx, source, s.Content.MaxBytes, packageID)
	if err != nil {
		return Draft{}, err
	}
	defer archive.Close()

	d := Draft{Definition: newDefinition("skill", ""), Revision: 1}
	d.Name = importedSkillName(archive.doc.Markdown, filename, d.ID)
	d.Document = archive.doc
	if _, err := ValidateDocument(d.Kind, d.Name, d.Document, false); err != nil {
		return Draft{}, err
	}
	d, err = s.writeSkillPackage(ctx, actor, space, d, d.Revision, packageID, func(asset Asset) ([]byte, error) {
		return readImportedSkillEntry(ctx, archive.entries[asset.Path], MaxResource)
	})
	if err != nil {
		return Draft{}, err
	}
	return d, s.Repo.CatalogCreate(ctx, actor, space, d)
}

func (s *Service) OverwriteSkill(ctx context.Context, actor, space, id string, revision int64, source io.Reader) (Draft, error) {
	if s.IsBuiltinSkill(id) {
		return Draft{}, ErrBuiltinReadOnly
	}
	d, err := s.Repo.CatalogDraft(ctx, actor, space, "skill", id)
	if err != nil {
		return Draft{}, err
	}
	if d.Revision != revision {
		return Draft{}, ErrDraft
	}
	if d.Archived {
		return Draft{}, ErrConfig
	}
	packageID := uuid.NewString()
	archive, err := parseImportedSkillArchive(ctx, source, s.Content.MaxBytes, packageID)
	if err != nil {
		return Draft{}, err
	}
	defer archive.Close()

	d.Document = archive.doc
	if _, err := ValidateDocument(d.Kind, d.Name, d.Document, false); err != nil {
		return Draft{}, err
	}
	d, err = s.writeSkillPackage(ctx, actor, space, d, d.Revision+1, packageID, func(asset Asset) ([]byte, error) {
		return readImportedSkillEntry(ctx, archive.entries[asset.Path], MaxResource)
	})
	if err != nil {
		return Draft{}, err
	}
	if err := s.Repo.CatalogSave(ctx, actor, space, d); err != nil {
		return Draft{}, err
	}
	d.Revision++
	return d, nil
}

func isIgnoredSkillImportPath(name string) bool {
	trimmed := strings.TrimSuffix(strings.TrimPrefix(name, "./"), "/")
	if trimmed == "" {
		return false
	}
	segments := strings.Split(trimmed, "/")
	for _, segment := range segments {
		if segment == "__MACOSX" {
			return true
		}
	}
	base := segments[len(segments)-1]
	return strings.EqualFold(base, ".DS_Store") ||
		strings.EqualFold(base, "Thumbs.db") ||
		(len(base) > 2 && strings.HasPrefix(base, "._"))
}

func importedSkillName(markdown, filename, id string) string {
	if name := normalizeSkillImportName(ExtractSkillName(markdown)); name != "" {
		return name
	}
	base := path.Base(strings.ReplaceAll(filename, "\\", "/"))
	base = strings.TrimSuffix(base, path.Ext(base))
	if name := normalizeSkillImportName(base); name != "" {
		return name
	}
	return "skill-" + id[:8]
}

func normalizeSkillImportName(raw string) string {
	name := strings.ToLower(strings.TrimSpace(raw))
	name = strings.Trim(skillImportSeparator.ReplaceAllString(name, "-"), "-_")
	if name == "" {
		return ""
	}
	if name[0] < 'a' || name[0] > 'z' {
		name = "skill-" + name
	}
	return name[:min(len(name), 64)]
}

func readImportedSkillEntry(ctx context.Context, entry *zip.File, max int64) ([]byte, error) {
	if entry.UncompressedSize64 > uint64(max) {
		return nil, ErrConfig
	}
	in, err := entry.Open()
	if err != nil {
		return nil, ErrConfig
	}
	defer in.Close()
	data, err := io.ReadAll(io.LimitReader(storage.ContextReader{Context: ctx, Reader: in}, max+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || uint64(len(data)) != entry.UncompressedSize64 || int64(len(data)) > max {
		return nil, ErrConfig
	}
	return data, nil
}

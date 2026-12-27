package catalog

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
)

const (
	maxBuiltinManifestBytes = 1 << 20
	maxBuiltinTotalBytes    = 32 << 20

	BuiltinFormatZip = "zip"
	BuiltinSourceTOS = "tos"
)

var (
	// ErrBuiltinReadOnly is returned when a caller attempts to mutate or delete a built-in Skill.
	ErrBuiltinReadOnly = errors.New("builtin_skill_readonly")

	builtinSkillAuditNamespace = uuid.MustParse("7f4c9d3a-4b2e-4f10-9a81-6e3b5c2d9f11")
)

// BuiltinSkillAuditTargetID derives a stable 36-char UUID for audit_logs.target_id.
func BuiltinSkillAuditTargetID(skillID string) string {
	return uuid.NewSHA1(builtinSkillAuditNamespace, []byte(skillID)).String()
}

// BuiltinSkillState stores a space's persisted toggle override for a built-in Skill.
type BuiltinSkillState struct {
	SkillID   string
	Enabled   bool
	UpdatedAt time.Time
}

// BuiltinSkillStateStore persists per-space enable/disable state for built-in Skills.
type BuiltinSkillStateStore interface {
	ListBuiltinSkillStates(ctx context.Context, actor, space string) (map[string]BuiltinSkillState, error)
	SetBuiltinSkillEnabled(ctx context.Context, actor, space, skillID string, enabled bool) (BuiltinSkillState, error)
}

// BuiltinArtifact is the raw package payload returned by a BuiltinSourceDriver.
type BuiltinArtifact struct {
	Format string
	Data   []byte
}

// BuiltinSourceDriver validates and fetches built-in Skill package bytes for a
// specific storage backend (e.g. "tos", and future backends such as "s3", "oss",
// "http", or "git").
type BuiltinSourceDriver interface {
	Validate(raw json.RawMessage) error
	Fetch(ctx context.Context, raw json.RawMessage, maxBytes int64) (BuiltinArtifact, error)
}

// TOSSourceDriver loads built-in Skill archives from the deployment's configured TOS bucket.
type TOSSourceDriver struct {
	Blobs storage.BlobStore
}

type tosBuiltinSource struct {
	Type      string `json:"type"`
	Key       string `json:"key"`
	Format    string `json:"format,omitempty"`
	VersionID string `json:"version_id,omitempty"`
}

func decodeTOSSource(raw json.RawMessage) (tosBuiltinSource, error) {
	var src tosBuiltinSource
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&src); err != nil {
		return tosBuiltinSource{}, fmt.Errorf("invalid tos source: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return tosBuiltinSource{}, errors.New("invalid tos source: trailing data")
	}
	src.Format = strings.ToLower(strings.TrimSpace(src.Format))
	if src.Format == "" {
		src.Format = BuiltinFormatZip
	}
	if src.Format != BuiltinFormatZip {
		return tosBuiltinSource{}, fmt.Errorf("unsupported tos source format %q", src.Format)
	}
	src.Key = strings.TrimSpace(src.Key)
	if err := validateBuiltinTOSKey(src.Key, src.Format); err != nil {
		return tosBuiltinSource{}, err
	}
	src.VersionID = strings.TrimSpace(src.VersionID)
	if !utf8.ValidString(src.VersionID) || len(src.VersionID) > 256 || strings.ContainsAny(src.VersionID, "\r\n\x00") {
		return tosBuiltinSource{}, errors.New("invalid tos source version_id")
	}
	return src, nil
}

func (d TOSSourceDriver) Validate(raw json.RawMessage) error {
	_, err := decodeTOSSource(raw)
	return err
}

func (d TOSSourceDriver) Fetch(ctx context.Context, raw json.RawMessage, maxBytes int64) (BuiltinArtifact, error) {
	if d.Blobs == nil {
		return BuiltinArtifact{}, errors.New("tos source requires a configured TOS blob store")
	}
	src, err := decodeTOSSource(raw)
	if err != nil {
		return BuiltinArtifact{}, err
	}
	rc, err := d.Blobs.Open(ctx, src.Key, src.VersionID)
	if err != nil {
		return BuiltinArtifact{}, fmt.Errorf("download TOS object %q: %w", src.Key, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(storage.ContextReader{Context: ctx, Reader: rc}, maxBytes+1))
	if err != nil {
		return BuiltinArtifact{}, fmt.Errorf("read TOS object %q: %w", src.Key, err)
	}
	if int64(len(data)) > maxBytes {
		return BuiltinArtifact{}, fmt.Errorf("TOS object %q exceeds %d bytes limit", src.Key, maxBytes)
	}
	return BuiltinArtifact{Format: src.Format, Data: data}, nil
}

// DefaultBuiltinSourceDrivers returns the built-in Skill source drivers supported
// by default. Additional platform drivers can be added to the returned map.
func DefaultBuiltinSourceDrivers(blobs storage.BlobStore) map[string]BuiltinSourceDriver {
	return map[string]BuiltinSourceDriver{
		BuiltinSourceTOS: TOSSourceDriver{Blobs: blobs},
	}
}

// BuiltinSkill is an immutable, pre-validated Skill loaded from a configured source.
type BuiltinSkill struct {
	ID             string
	Name           string
	Title          string
	Description    string
	Version        string
	Format         string
	SourceType     string
	DefaultEnabled bool
	SHA256         string
	Markdown       string
	Assets         []Asset
	Directories    []string
	files          map[string][]byte
}

// BuiltinRegistry holds the validated built-in Skills configured for this server.
type BuiltinRegistry struct {
	ordered []*BuiltinSkill
	byID    map[string]*BuiltinSkill
}

type builtinManifestFile struct {
	SchemaVersion int                    `json:"schema_version"`
	Skills        []builtinManifestEntry `json:"skills"`
}

type builtinManifestEntry struct {
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	Title          string          `json:"title,omitempty"`
	Description    string          `json:"description,omitempty"`
	Version        string          `json:"version,omitempty"`
	SHA256         string          `json:"sha256,omitempty"`
	DefaultEnabled bool            `json:"default_enabled,omitempty"`
	Source         json.RawMessage `json:"source"`
}

type validatedBuiltinEntry struct {
	id             string
	name           string
	title          string
	description    string
	version        string
	sha256         string
	defaultEnabled bool
	sourceType     string
	sourceRaw      json.RawMessage
}

// ValidateBuiltinManifest statically verifies the manifest JSON structure and all
// source descriptors using the default drivers without contacting external platforms.
func ValidateBuiltinManifest(manifestPath string) error {
	return ValidateBuiltinManifestWithDrivers(manifestPath, DefaultBuiltinSourceDrivers(nil))
}

// ValidateBuiltinManifestWithDrivers statically verifies the manifest JSON structure
// against the provided source drivers.
func ValidateBuiltinManifestWithDrivers(manifestPath string, drivers map[string]BuiltinSourceDriver) error {
	_, err := parseBuiltinManifest(manifestPath, drivers)
	return err
}

// LoadBuiltinRegistry parses the manifest JSON, fetches each Skill archive using
// the driver matching source.type, verifies optional SHA-256 digests and package
// contents, and returns an immutable BuiltinRegistry.
func LoadBuiltinRegistry(ctx context.Context, manifestPath string, drivers map[string]BuiltinSourceDriver) (*BuiltinRegistry, error) {
	entries, err := parseBuiltinManifest(manifestPath, drivers)
	if err != nil {
		return nil, err
	}
	reg := &BuiltinRegistry{
		ordered: make([]*BuiltinSkill, 0, len(entries)),
		byID:    make(map[string]*BuiltinSkill, len(entries)),
	}
	for _, entry := range entries {
		driver := drivers[entry.sourceType]
		artifact, err := driver.Fetch(ctx, entry.sourceRaw, maxBuiltinTotalBytes)
		if err != nil {
			return nil, fmt.Errorf("builtin skill %q (source=%s): %w", entry.id, entry.sourceType, err)
		}
		if entry.sha256 != "" {
			sum := sha256.Sum256(artifact.Data)
			actual := hex.EncodeToString(sum[:])
			if actual != entry.sha256 {
				return nil, fmt.Errorf("builtin skill %q: sha256 mismatch: got %s, want %s", entry.id, actual, entry.sha256)
			}
		}
		format := strings.ToLower(strings.TrimSpace(artifact.Format))
		if format == "" {
			format = BuiltinFormatZip
		}
		markdown, assets, directories, files, err := unpackBuiltinArtifact(format, artifact.Data)
		if err != nil {
			return nil, fmt.Errorf("builtin skill %q: %w", entry.id, err)
		}
		description := entry.description
		if description == "" {
			description = ExtractSkillDescription(markdown)
		}
		skill := &BuiltinSkill{
			ID:             entry.id,
			Name:           entry.name,
			Title:          entry.title,
			Description:    description,
			Version:        entry.version,
			Format:         format,
			SourceType:     entry.sourceType,
			DefaultEnabled: entry.defaultEnabled,
			SHA256:         hashBuiltinFiles(files),
			Markdown:       markdown,
			Assets:         assets,
			Directories:    directories,
			files:          files,
		}
		reg.ordered = append(reg.ordered, skill)
		reg.byID[entry.id] = skill
	}
	return reg, nil
}

func unpackBuiltinArtifact(format string, data []byte) (string, []Asset, []string, map[string][]byte, error) {
	switch format {
	case BuiltinFormatZip:
		return loadBuiltinSkillZipBytes(data)
	default:
		return "", nil, nil, nil, fmt.Errorf("unsupported builtin skill format %q", format)
	}
}

func parseBuiltinManifest(manifestPath string, drivers map[string]BuiltinSourceDriver) ([]validatedBuiltinEntry, error) {
	cleanPath := filepath.Clean(strings.TrimSpace(manifestPath))
	if cleanPath == "" || cleanPath == "." {
		return nil, errors.New("skills.builtin_manifest path is empty")
	}
	f, err := os.Open(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("open builtin skills manifest: %w", err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxBuiltinManifestBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read builtin skills manifest: %w", err)
	}
	if len(raw) > maxBuiltinManifestBytes {
		return nil, errors.New("builtin skills manifest exceeds 1 MiB")
	}
	var manifest builtinManifestFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("decode builtin skills manifest: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("builtin skills manifest must contain a single JSON document")
	}
	if manifest.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported builtin skills manifest schema_version: %d", manifest.SchemaVersion)
	}

	out := make([]validatedBuiltinEntry, 0, len(manifest.Skills))
	seenIDs := make(map[string]bool, len(manifest.Skills))
	seenNames := make(map[string]bool, len(manifest.Skills))
	for i, entry := range manifest.Skills {
		id := strings.TrimSpace(entry.ID)
		if !ValidName(id) {
			return nil, fmt.Errorf("builtin skill[%d]: invalid id %q", i, entry.ID)
		}
		if seenIDs[id] {
			return nil, fmt.Errorf("builtin skill[%d]: duplicate id %q", i, id)
		}
		seenIDs[id] = true

		name := strings.TrimSpace(entry.Name)
		if name == "" {
			name = id
		}
		if !ValidName(name) {
			return nil, fmt.Errorf("builtin skill %q: invalid name %q", id, entry.Name)
		}
		if seenNames[name] {
			return nil, fmt.Errorf("builtin skill %q: duplicate name %q", id, name)
		}
		seenNames[name] = true

		title := strings.TrimSpace(entry.Title)
		if !utf8.ValidString(title) || len(title) > 128 {
			return nil, fmt.Errorf("builtin skill %q: invalid title", id)
		}
		description := strings.TrimSpace(entry.Description)
		if !utf8.ValidString(description) || len(description) > 1024 {
			return nil, fmt.Errorf("builtin skill %q: invalid description", id)
		}
		version := strings.TrimSpace(entry.Version)
		if version == "" {
			version = "1.0.0"
		}
		if !ValidLabel(version) {
			return nil, fmt.Errorf("builtin skill %q: invalid version %q", id, entry.Version)
		}
		digest := strings.ToLower(strings.TrimSpace(entry.SHA256))
		if digest != "" && !hashPattern.MatchString(digest) {
			return nil, fmt.Errorf("builtin skill %q: sha256 must be 64 lowercase hex characters", id)
		}

		sourceRaw := bytes.TrimSpace(entry.Source)
		if len(sourceRaw) == 0 || bytes.Equal(sourceRaw, []byte("null")) {
			return nil, fmt.Errorf("builtin skill %q: source is required", id)
		}
		var header struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(sourceRaw, &header); err != nil {
			return nil, fmt.Errorf("builtin skill %q: source must be a JSON object: %w", id, err)
		}
		sourceType := strings.ToLower(strings.TrimSpace(header.Type))
		if sourceType == "" {
			return nil, fmt.Errorf("builtin skill %q: source.type is required", id)
		}
		driver, ok := drivers[sourceType]
		if !ok || driver == nil {
			return nil, fmt.Errorf("builtin skill %q: unsupported source.type %q", id, sourceType)
		}
		if err := driver.Validate(sourceRaw); err != nil {
			return nil, fmt.Errorf("builtin skill %q: %w", id, err)
		}

		out = append(out, validatedBuiltinEntry{
			id:             id,
			name:           name,
			title:          title,
			description:    description,
			version:        version,
			sha256:         digest,
			defaultEnabled: entry.DefaultEnabled,
			sourceType:     sourceType,
			sourceRaw:      sourceRaw,
		})
	}
	return out, nil
}

func validateBuiltinTOSKey(key, format string) error {
	if key == "" {
		return errors.New("tos source key is required")
	}
	if strings.HasPrefix(strings.ToLower(key), "tos://") {
		return errors.New("tos source key must be an object key inside tos.bucket, not a tos:// URI")
	}
	if len(key) > 1024 || !utf8.ValidString(key) || strings.HasPrefix(key, "/") || strings.ContainsAny(key, "\\\x00\r\n") {
		return fmt.Errorf("invalid tos source key %q", key)
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("invalid tos source key %q", key)
		}
	}
	if format == BuiltinFormatZip && !strings.HasSuffix(strings.ToLower(key), ".zip") {
		return fmt.Errorf("tos source key %q must point to a .zip object", key)
	}
	return nil
}

// Skills returns all registered built-in Skills in manifest order.
func (r *BuiltinRegistry) Skills() []*BuiltinSkill {
	if r == nil || len(r.ordered) == 0 {
		return nil
	}
	return slices.Clone(r.ordered)
}

// Get returns the built-in Skill with the given ID.
func (r *BuiltinRegistry) Get(id string) (*BuiltinSkill, bool) {
	if r == nil {
		return nil, false
	}
	s, ok := r.byID[id]
	return s, ok
}

// Has reports whether id belongs to a configured built-in Skill.
func (r *BuiltinRegistry) Has(id string) bool {
	_, ok := r.Get(id)
	return ok
}

// Files returns a defensive copy of the validated file contents for a built-in Skill.
func (r *BuiltinRegistry) Files(skillID, digest string) (map[string][]byte, bool) {
	s, ok := r.Get(skillID)
	if !ok || digest == "" || s.SHA256 != digest {
		return nil, false
	}
	out := make(map[string][]byte, len(s.files))
	for name, data := range s.files {
		out[name] = slices.Clone(data)
	}
	return out, true
}

// LatestFiles returns the current SHA-256 digest and a defensive copy of the
// validated file contents for a configured built-in Skill regardless of any
// older digest pinned in a historical session.
func (r *BuiltinRegistry) LatestFiles(skillID string) (string, map[string][]byte, bool) {
	s, ok := r.Get(skillID)
	if !ok || s.SHA256 == "" || len(s.files) == 0 {
		return "", nil, false
	}
	out := make(map[string][]byte, len(s.files))
	for name, data := range s.files {
		out[name] = slices.Clone(data)
	}
	return s.SHA256, out, true
}

// LatestRunSkill returns the current run.Skill metadata for a configured built-in Skill.
func (r *BuiltinRegistry) LatestRunSkill(skillID string) (run.Skill, bool) {
	s, ok := r.Get(skillID)
	if !ok || s.SHA256 == "" {
		return run.Skill{}, false
	}
	return s.ToRunSkill(), true
}

// ToRunSkill converts a built-in Skill into a run.Skill value for session attachment.
func (s *BuiltinSkill) ToRunSkill() run.Skill {
	resources := make([]run.SkillResource, 0, len(s.Assets))
	for _, a := range s.Assets {
		resources = append(resources, run.SkillResource{
			Path:      a.Path,
			SHA256:    a.SHA256,
			Size:      a.Size,
			MediaType: a.MediaType,
		})
	}
	return run.Skill{
		ID:          s.ID,
		Name:        s.Name,
		Description: s.Description,
		Version:     s.Version,
		SHA256:      s.SHA256,
		Markdown:    s.Markdown,
		Resources:   resources,
	}
}

func (s *BuiltinSkill) definition(enabled bool, updatedAt time.Time, includeDescription bool) Definition {
	en := enabled
	d := Definition{
		ID:            s.ID,
		Kind:          "skill",
		Name:          s.Name,
		Title:         s.Title,
		Archived:      !enabled,
		Builtin:       true,
		Enabled:       &en,
		LatestVersion: s.Version,
		UpdatedAt:     updatedAt,
	}
	if includeDescription {
		desc := s.Description
		d.Description = &desc
	}
	return d
}

func (s *BuiltinSkill) draft(enabled bool, updatedAt time.Time) Draft {
	assets := make([]Asset, len(s.Assets))
	copy(assets, s.Assets)
	dirs := slices.Clone(s.Directories)
	return Draft{
		Definition: s.definition(enabled, updatedAt, true),
		Revision:   1,
		Document: Document{
			Markdown:    s.Markdown,
			Assets:      assets,
			Directories: dirs,
		},
	}
}

func detectZipRootPrefix(z *zip.Reader) string {
	var common string
	hasRootSkillDoc := false
	for _, entry := range z.File {
		if isIgnoredSkillImportPath(entry.Name) {
			continue
		}
		name := strings.TrimPrefix(entry.Name, "./")
		name = strings.TrimSuffix(name, "/")
		if name == "" {
			continue
		}
		if name == resource.SkillDocumentPath && entry.Mode().IsRegular() {
			hasRootSkillDoc = true
		}
		top, _, hasSlash := strings.Cut(name, "/")
		if !hasSlash && !entry.Mode().IsDir() {
			return ""
		}
		if common == "" {
			common = top
		} else if common != top {
			return ""
		}
	}
	if hasRootSkillDoc || common == "" {
		return ""
	}
	prefix := common + "/"
	for _, entry := range z.File {
		if isIgnoredSkillImportPath(entry.Name) {
			continue
		}
		name := strings.TrimPrefix(entry.Name, "./")
		if name == prefix+resource.SkillDocumentPath && entry.Mode().IsRegular() {
			return prefix
		}
	}
	return ""
}

func loadBuiltinSkillZipBytes(zipData []byte) (string, []Asset, []string, map[string][]byte, error) {
	if int64(len(zipData)) > maxBuiltinTotalBytes {
		return "", nil, nil, nil, errors.New("builtin skill zip exceeds 32 MiB")
	}
	z, err := zip.NewReader(bytes.NewReader(zipData), int64(len(zipData)))
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return "", nil, nil, nil, fmt.Errorf("open skill zip: %w", err)
	}

	stripPrefix := detectZipRootPrefix(z)
	files := make(map[string][]byte)
	assets := make([]Asset, 0)
	directories := make([]string, 0)
	var totalBytes int64

	for _, entry := range z.File {
		if isIgnoredSkillImportPath(entry.Name) {
			continue
		}
		name := strings.TrimPrefix(entry.Name, "./")
		if stripPrefix != "" {
			if name == strings.TrimSuffix(stripPrefix, "/") || name == stripPrefix {
				continue
			}
			name = strings.TrimPrefix(name, stripPrefix)
		}
		mode := entry.Mode()
		if mode.IsDir() && name == "" {
			continue
		}
		name = strings.TrimSuffix(name, "/")
		if mode&os.ModeSymlink != 0 {
			return "", nil, nil, nil, fmt.Errorf("symlink not allowed in builtin skill zip: %s", name)
		}
		if mode.IsDir() {
			if !resource.ValidSkillPath(name) {
				return "", nil, nil, nil, fmt.Errorf("invalid directory path in zip: %s", name)
			}
			directories = append(directories, name)
			if len(directories) > maxSkillEntries {
				return "", nil, nil, nil, errors.New("too many directories in builtin skill")
			}
			continue
		}
		if !mode.IsRegular() {
			return "", nil, nil, nil, fmt.Errorf("unsupported file type in zip: %s", name)
		}
		if name != resource.SkillDocumentPath && !resource.ValidSkillPath(name) {
			return "", nil, nil, nil, fmt.Errorf("invalid file path in zip: %s", name)
		}
		if _, dup := files[name]; dup {
			return "", nil, nil, nil, fmt.Errorf("duplicate file in zip: %s", name)
		}
		limit := int64(MaxResource)
		if name == resource.SkillDocumentPath {
			limit = MaxDocument
		}
		rc, err := entry.Open()
		if err != nil {
			return "", nil, nil, nil, err
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, limit+1))
		closeErr := rc.Close()
		if readErr != nil {
			return "", nil, nil, nil, readErr
		}
		if closeErr != nil {
			return "", nil, nil, nil, closeErr
		}
		if int64(len(data)) > limit {
			return "", nil, nil, nil, fmt.Errorf("zip entry %s exceeds size limit", name)
		}
		totalBytes += int64(len(data))
		if totalBytes > maxBuiltinTotalBytes {
			return "", nil, nil, nil, errors.New("builtin skill exceeds 32 MiB total size limit")
		}
		files[name] = data
		if name != resource.SkillDocumentPath {
			if len(assets) >= maxSkillEntries {
				return "", nil, nil, nil, errors.New("too many files in builtin skill")
			}
			assets = append(assets, makeBuiltinAsset(name, data))
		}
	}
	return finalizeBuiltinSkillContent(files, assets, directories)
}

func makeBuiltinAsset(rel string, data []byte) Asset {
	media := mime.TypeByExtension(strings.ToLower(path.Ext(rel)))
	if media == "" {
		media = "application/octet-stream"
	}
	sum := sha256.Sum256(data)
	return Asset{
		Path:      rel,
		SHA256:    hex.EncodeToString(sum[:]),
		Size:      int64(len(data)),
		MediaType: media,
	}
}

func finalizeBuiltinSkillContent(files map[string][]byte, assets []Asset, directories []string) (string, []Asset, []string, map[string][]byte, error) {
	docBytes, ok := files[resource.SkillDocumentPath]
	if !ok {
		return "", nil, nil, nil, ErrSkillDocumentMissing
	}
	if !utf8.Valid(docBytes) || strings.TrimSpace(string(docBytes)) == "" {
		return "", nil, nil, nil, errors.New("SKILL.md must be non-empty UTF-8 text")
	}
	slices.SortFunc(assets, func(a, b Asset) int { return strings.Compare(a.Path, b.Path) })
	slices.Sort(directories)
	return string(docBytes), assets, directories, files, nil
}

func hashBuiltinFiles(files map[string][]byte) string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	h := sha256.New()
	for _, name := range names {
		data := files[name]
		_, _ = h.Write([]byte(name))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(strconv.Itoa(len(data))))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil))
}

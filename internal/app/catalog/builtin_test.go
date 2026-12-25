package catalog

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/domain/storage"
)

type memBuiltinStateStore struct {
	states map[string]map[string]BuiltinSkillState
}

func (m *memBuiltinStateStore) ListBuiltinSkillStates(_ context.Context, _, space string) (map[string]BuiltinSkillState, error) {
	out := make(map[string]BuiltinSkillState)
	for k, v := range m.states[space] {
		out[k] = v
	}
	return out, nil
}

func (m *memBuiltinStateStore) SetBuiltinSkillEnabled(_ context.Context, _, space, skillID string, enabled bool) (BuiltinSkillState, error) {
	if m.states == nil {
		m.states = make(map[string]map[string]BuiltinSkillState)
	}
	if m.states[space] == nil {
		m.states[space] = make(map[string]BuiltinSkillState)
	}
	st := BuiltinSkillState{SkillID: skillID, Enabled: enabled, UpdatedAt: time.Now().UTC()}
	m.states[space][skillID] = st
	return st, nil
}

type memBuiltinBlobStore struct {
	objects  map[string][]byte
	versions map[string]string
}

func (m *memBuiltinBlobStore) PutNew(context.Context, string, io.Reader, int64, string) (storage.BlobInfo, error) {
	return storage.BlobInfo{}, nil
}
func (m *memBuiltinBlobStore) Overwrite(context.Context, string, io.Reader, int64, string) (storage.BlobInfo, error) {
	return storage.BlobInfo{}, nil
}
func (m *memBuiltinBlobStore) Open(_ context.Context, key, versionID string) (io.ReadCloser, error) {
	if wantVer, ok := m.versions[key]; ok && wantVer != versionID {
		return nil, storage.ErrBlobNotFound
	}
	data, ok := m.objects[key]
	if !ok {
		return nil, storage.ErrBlobNotFound
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}
func (m *memBuiltinBlobStore) URI(key string) string       { return "tos://test/" + key }
func (m *memBuiltinBlobStore) Check(context.Context) error { return nil }

type mockExternalDriver struct {
	byURL map[string][]byte
}

func (d mockExternalDriver) Validate(raw json.RawMessage) error {
	var src struct {
		Type   string `json:"type"`
		URL    string `json:"url"`
		Format string `json:"format,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&src); err != nil {
		return err
	}
	if !strings.HasPrefix(src.URL, "https://") {
		return errors.New("url must start with https://")
	}
	return nil
}

func (d mockExternalDriver) Fetch(_ context.Context, raw json.RawMessage, _ int64) (BuiltinArtifact, error) {
	var src struct {
		URL    string `json:"url"`
		Format string `json:"format,omitempty"`
	}
	if err := json.Unmarshal(raw, &src); err != nil {
		return BuiltinArtifact{}, err
	}
	rawBytes, ok := d.byURL[src.URL]
	if !ok {
		return BuiltinArtifact{}, errors.New("not found")
	}
	return BuiltinArtifact{Format: src.Format, Data: rawBytes}, nil
}

func makeTestZip(t *testing.T, entries map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func TestLoadBuiltinRegistryFromMultipleSources(t *testing.T) {
	root := t.TempDir()

	// 1. TOS wrapped top-level folder zip + frontmatter description + sha256 + version_id
	alphaZip, alphaSHA := makeTestZip(t, map[string]string{
		"alpha/SKILL.md":       "---\nname: alpha\ndescription: Frontmatter alpha desc\n---\n# Alpha\n",
		"alpha/scripts/run.sh": "#!/bin/sh\necho ok\n",
	})

	// 2. Pluggable external platform source driver (proves extensibility beyond TOS)
	betaZip, betaSHA := makeTestZip(t, map[string]string{
		"SKILL.md":        "# Beta Skill\nHello\n",
		"scripts/beta.sh": "#!/bin/sh\necho beta\n",
	})

	blobs := &memBuiltinBlobStore{
		objects: map[string][]byte{
			"mass/builtin-skills/alpha-1.0.0.zip": alphaZip,
		},
		versions: map[string]string{
			"mass/builtin-skills/alpha-1.0.0.zip": "ver-alpha-1",
		},
	}
	drivers := DefaultBuiltinSourceDrivers(blobs)
	drivers["http"] = mockExternalDriver{
		byURL: map[string][]byte{
			"https://artifacts.example.com/skills/beta-2.1.0.zip": betaZip,
		},
	}

	manifestPath := filepath.Join(root, "builtin-skills.json")
	manifestJSON := `{
		"schema_version": 1,
		"skills": [
			{
				"id": "alpha",
				"name": "alpha",
				"title": "Alpha 工具",
				"version": "1.0.0",
				"sha256": "` + alphaSHA + `",
				"default_enabled": false,
				"source": {
					"type": "tos",
					"key": "mass/builtin-skills/alpha-1.0.0.zip",
					"format": "zip",
					"version_id": "ver-alpha-1"
				}
			},
			{
				"id": "beta",
				"name": "beta",
				"description": "Explicit beta description",
				"version": "2.1.0",
				"sha256": "` + betaSHA + `",
				"default_enabled": true,
				"source": {
					"type": "http",
					"url": "https://artifacts.example.com/skills/beta-2.1.0.zip",
					"format": "zip"
				}
			}
		]
	}`
	if err := os.WriteFile(manifestPath, []byte(manifestJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	reg, err := LoadBuiltinRegistry(ctx, manifestPath, drivers)
	if err != nil {
		t.Fatalf("LoadBuiltinRegistry: %v", err)
	}
	skills := reg.Skills()
	if len(skills) != 2 {
		t.Fatalf("len(skills) = %d, want 2", len(skills))
	}
	if skills[0].Description != "Frontmatter alpha desc" || skills[0].SourceType != "tos" || skills[0].Format != "zip" {
		t.Fatalf("alpha unexpected fields: %+v", skills[0])
	}
	if skills[1].Description != "Explicit beta description" || !skills[1].DefaultEnabled || skills[1].SourceType != "http" {
		t.Fatalf("beta unexpected fields: %+v", skills[1])
	}
	if len(skills[0].Assets) != 1 || skills[0].Assets[0].Path != "scripts/run.sh" {
		t.Fatalf("alpha assets = %+v, want scripts/run.sh (wrapper dir stripped)", skills[0].Assets)
	}
	if files, ok := reg.Files("alpha", skills[0].SHA256); !ok || len(files) != 2 {
		t.Fatalf("Files(alpha) ok=%v len=%d", ok, len(files))
	}
	if _, ok := reg.Files("alpha", strings.Repeat("0", 64)); ok {
		t.Fatal("expected Files with mismatched sha256 to return false")
	}

	// Verify Service list, toggle, enabled injection, draft view, and read-only guards.
	store := &memBuiltinStateStore{}
	svc := &Service{
		BuiltinRegistry:   reg,
		BuiltinStateStore: store,
	}
	listed, err := svc.ListBuiltinSkills(ctx, "u1", "space1", true)
	if err != nil {
		t.Fatalf("ListBuiltinSkills: %v", err)
	}
	if len(listed) != 2 || !listed[0].Builtin || *listed[0].Enabled || !*listed[1].Enabled {
		t.Fatalf("unexpected listed definitions: %+v", listed)
	}

	updated, err := svc.SetBuiltinSkillEnabled(ctx, "u1", "space1", "alpha", true)
	if err != nil {
		t.Fatalf("SetBuiltinSkillEnabled: %v", err)
	}
	if updated.Enabled == nil || !*updated.Enabled || updated.Archived {
		t.Fatalf("unexpected updated definition: %+v", updated)
	}

	enabledRunSkills, err := svc.EnabledBuiltinSkills(ctx, "u1", "space1")
	if err != nil {
		t.Fatalf("EnabledBuiltinSkills: %v", err)
	}
	if len(enabledRunSkills) != 2 {
		t.Fatalf("len(enabledRunSkills) = %d, want 2", len(enabledRunSkills))
	}
	if enabledRunSkills[0].ObjectID != "" || enabledRunSkills[0].SHA256 != skills[0].SHA256 {
		t.Fatalf("unexpected run skill: %+v", enabledRunSkills[0])
	}

	draft, err := svc.Draft(ctx, "u1", "space1", "skill", "alpha")
	if err != nil {
		t.Fatalf("Draft(alpha): %v", err)
	}
	if !draft.Builtin || !strings.Contains(draft.Document.Markdown, "# Alpha") {
		t.Fatalf("unexpected draft: %+v", draft)
	}

	if err := svc.Delete(ctx, "u1", "space1", "skill", "alpha"); !errors.Is(err, ErrBuiltinReadOnly) {
		t.Fatalf("Delete err = %v, want ErrBuiltinReadOnly", err)
	}
	if _, err := svc.Save(ctx, "u1", "space1", "skill", "alpha", 1, Document{Markdown: "x"}); !errors.Is(err, ErrBuiltinReadOnly) {
		t.Fatalf("Save err = %v, want ErrBuiltinReadOnly", err)
	}
	if _, err := svc.Copy(ctx, "u1", "space1", "skill", "alpha", "alpha_copy"); !errors.Is(err, ErrBuiltinReadOnly) {
		t.Fatalf("Copy err = %v, want ErrBuiltinReadOnly", err)
	}
	if _, err := svc.Publish(ctx, "u1", "space1", "skill", "alpha", "v1", 1, false); !errors.Is(err, ErrBuiltinReadOnly) {
		t.Fatalf("Publish err = %v, want ErrBuiltinReadOnly", err)
	}
	if _, err := svc.Upload(ctx, "u1", "space1", "skill", "alpha", "a.txt", "text/plain", 1, strings.NewReader("hi")); !errors.Is(err, ErrBuiltinReadOnly) {
		t.Fatalf("Upload err = %v, want ErrBuiltinReadOnly", err)
	}
	if _, err := svc.OverwriteSkill(ctx, "u1", "space1", "alpha", 1, strings.NewReader("")); !errors.Is(err, ErrBuiltinReadOnly) {
		t.Fatalf("OverwriteSkill err = %v, want ErrBuiltinReadOnly", err)
	}
}

func TestLoadBuiltinRegistryValidationAndIntegrityErrors(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()

	cases := []struct {
		name string
		body string
	}{
		{"unknown_field", `{"schema_version":1,"skills":[],"extra":true}`},
		{"missing_source", `{"schema_version":1,"skills":[{"id":"a","name":"a"}]}`},
		{"missing_source_type", `{"schema_version":1,"skills":[{"id":"a","name":"a","source":{"key":"a.zip"}}]}`},
		{"unsupported_source_type", `{"schema_version":1,"skills":[{"id":"a","name":"a","source":{"type":"s3","key":"a.zip"}}]}`},
		{"unknown_tos_source_field", `{"schema_version":1,"skills":[{"id":"a","name":"a","source":{"type":"tos","key":"a.zip","extra":1}}]}`},
		{"tos_uri_not_key", `{"schema_version":1,"skills":[{"id":"a","name":"a","source":{"type":"tos","key":"tos://bucket/a.zip"}}]}`},
		{"non_zip_key", `{"schema_version":1,"skills":[{"id":"a","name":"a","source":{"type":"tos","key":"builtin/a.tar.gz"}}]}`},
		{"path_traversal_key", `{"schema_version":1,"skills":[{"id":"a","name":"a","source":{"type":"tos","key":"builtin/../a.zip"}}]}`},
		{"unsupported_source_format", `{"schema_version":1,"skills":[{"id":"a","name":"a","source":{"type":"tos","key":"builtin/a.tar.gz","format":"tar.gz"}}]}`},
		{"top_level_format_rejected", `{"schema_version":1,"skills":[{"id":"a","name":"a","format":"zip","source":{"type":"tos","key":"builtin/a.zip"}}]}`},
		{"bad_sha256", `{"schema_version":1,"skills":[{"id":"a","name":"a","sha256":"not-hex","source":{"type":"tos","key":"builtin/a.zip"}}]}`},
	}
	for _, tc := range cases {
		p := filepath.Join(root, tc.name+".json")
		_ = os.WriteFile(p, []byte(tc.body), 0o644)
		if err := ValidateBuiltinManifest(p); err == nil {
			t.Fatalf("case %s: expected validation error", tc.name)
		}
	}

	// SHA-256 mismatch against downloaded TOS zip rejected
	goodZip, _ := makeTestZip(t, map[string]string{"SKILL.md": "# Good\n"})
	blobs := &memBuiltinBlobStore{objects: map[string][]byte{"builtin/a.zip": goodZip}}
	drivers := DefaultBuiltinSourceDrivers(blobs)
	badSHA := filepath.Join(root, "mismatch.json")
	_ = os.WriteFile(badSHA, []byte(`{"schema_version":1,"skills":[{"id":"a","name":"a","sha256":"`+strings.Repeat("0", 64)+`","source":{"type":"tos","key":"builtin/a.zip"}}]}`), 0o644)
	if _, err := LoadBuiltinRegistry(ctx, badSHA, drivers); err == nil {
		t.Fatal("expected error for sha256 mismatch")
	}

	// Missing SKILL.md inside TOS zip rejected
	noDocZip, _ := makeTestZip(t, map[string]string{"scripts/only.sh": "#!/bin/sh\n"})
	blobs.objects["builtin/nodoc.zip"] = noDocZip
	noDocManifest := filepath.Join(root, "nodoc.json")
	_ = os.WriteFile(noDocManifest, []byte(`{"schema_version":1,"skills":[{"id":"nodoc","name":"nodoc","source":{"type":"tos","key":"builtin/nodoc.zip"}}]}`), 0o644)
	if _, err := LoadBuiltinRegistry(ctx, noDocManifest, drivers); err == nil {
		t.Fatal("expected error when SKILL.md is missing in zip")
	}
}

func TestExampleBuiltinSkillsManifestValid(t *testing.T) {
	manifest := filepath.Join("..", "..", "..", "configs", "builtin-skills.example.json")
	if err := ValidateBuiltinManifest(manifest); err != nil {
		t.Fatalf("ValidateBuiltinManifest(%s): %v", manifest, err)
	}
}

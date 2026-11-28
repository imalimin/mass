package resource_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
)

func bindSkillPackage(t *testing.T, f *resource.FileService, s *run.Snapshot, name, markdown string, files map[string]string) {
	t.Helper()
	skillObj, skillResources := putSkillPackage(t, context.Background(), f.Content, *s, markdown, files)
	s.Definition.Skills = append(s.Definition.Skills, run.Skill{
		ID: uuid.NewString(), VersionID: uuid.NewString(), Name: name, Version: "v1",
		ObjectID: skillObj.ID, SHA256: skillObj.SHA256, Resources: skillResources,
	})
}

func TestGlobWorkspaceAndSkillSearch(t *testing.T) {
	ctx := context.Background()
	f, s, wsDir := fileFixture(t)

	for rel, body := range map[string]string{
		"README.md":            "# Mass\n",
		"main.go":              "package main\n",
		"src/app.go":           "package src\n",
		"src/nested/util.go":   "package nested\n",
		"src/nested/notes.txt": "hello\n",
	} {
		if _, err := f.Write(ctx, s, resource.WriteFileInput{Path: rel, Content: body}); err != nil {
			t.Fatal(err)
		}
	}

	// Create a symlink inside the workspace; glob must safely ignore it.
	if err := os.Symlink("/etc/hosts", filepath.Join(wsDir, "escape.go")); err != nil {
		t.Fatal(err)
	}

	// 1. Recursive **/*.go matches root and nested files in lexical order, skipping symlink.
	res, err := f.Glob(ctx, s, resource.GlobInput{Pattern: "**/*.go"})
	if err != nil || !res.Complete || res.Truncated {
		t.Fatalf("glob **/*.go failed: err=%v res=%+v", err, res)
	}
	var out struct {
		Matches   []string `json:"matches"`
		Count     int      `json:"count"`
		Truncated bool     `json:"truncated"`
	}
	if err := json.Unmarshal(res.Data, &out); err != nil {
		t.Fatal(err)
	}
	want := []string{"main.go", "src/app.go", "src/nested/util.go"}
	if !slices.Equal(out.Matches, want) || out.Count != 3 || out.Truncated {
		t.Fatalf("glob **/*.go = %+v, want %v", out, want)
	}

	// 2. Subdirectory search with limit & truncation.
	res, err = f.Glob(ctx, s, resource.GlobInput{Pattern: "**/*", Path: "src", Limit: 2})
	if err != nil || res.Complete || !res.Truncated {
		t.Fatalf("glob truncated expectation failed: err=%v res=%+v", err, res)
	}
	out = struct {
		Matches   []string `json:"matches"`
		Count     int      `json:"count"`
		Truncated bool     `json:"truncated"`
	}{}
	if err := json.Unmarshal(res.Data, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Matches) != 2 || !out.Truncated {
		t.Fatalf("expected 2 truncated matches, got %+v", out)
	}

	// 3. Bound skill directory search returns $MASS_SKILLS_DIR/... paths readable by read_file.
	bindSkillPackage(t, f, &s, "rules", "# Rules\nCheck totals.\n", map[string]string{
		"scripts/check.py": "print('ok')\n",
		"assets/spec.md":   "spec\n",
	})
	res, err = f.Glob(ctx, s, resource.GlobInput{Pattern: "**/*.py", Path: "$MASS_SKILLS_DIR/rules"})
	if err != nil {
		t.Fatalf("glob skill failed: %v", err)
	}
	if err := json.Unmarshal(res.Data, &out); err != nil {
		t.Fatal(err)
	}
	wantSkill := []string{"$MASS_SKILLS_DIR/rules/scripts/check.py"}
	if !slices.Equal(out.Matches, wantSkill) {
		t.Fatalf("glob skill = %v, want %v", out.Matches, wantSkill)
	}
	if readRes, err := f.Read(ctx, s, resource.ReadFileInput{Path: out.Matches[0]}); err != nil || readRes.Status != "completed" {
		t.Fatalf("read_file on glob skill result failed: %v", err)
	}

	// 4. Invalid patterns and traversal paths fail cleanly with ErrInvalid.
	for _, bad := range []resource.GlobInput{
		{Pattern: "../secret"},
		{Pattern: "/etc/*"},
		{Pattern: "[unclosed"},
		{Pattern: "*", Path: "../outside"},
	} {
		if _, err := f.Glob(ctx, s, bad); !errors.Is(err, storage.ErrInvalid) {
			t.Fatalf("expected ErrInvalid for %+v, got %v", bad, err)
		}
	}
}

func TestGrepWorkspaceAndSkillSearch(t *testing.T) {
	ctx := context.Background()
	f, s, wsDir := fileFixture(t)

	for rel, body := range map[string]string{
		"src/alpha.go": "package src\n\nfunc HandleRequest() {\n\t// TODO: optimize cache\n\treturn\n}\n",
		"src/beta.txt": "line one\nliteral a.b[0]+ match\nLine Three todo\n",
	} {
		if _, err := f.Write(ctx, s, resource.WriteFileInput{Path: rel, Content: body}); err != nil {
			t.Fatal(err)
		}
	}
	// Write a binary file containing NUL bytes; grep must skip it and count skipped_files.
	if err := os.WriteFile(filepath.Join(wsDir, "src", "data.bin"), []byte{0x00, 'T', 'O', 'D', 'O', 0xff}, 0600); err != nil {
		t.Fatal(err)
	}

	type grepOutput struct {
		Matches       []resource.GrepMatch `json:"matches"`
		Count         int                  `json:"count"`
		FilesSearched int                  `json:"files_searched"`
		FilesMatched  int                  `json:"files_matched"`
		SkippedFiles  int                  `json:"skipped_files"`
		Truncated     bool                 `json:"truncated"`
	}
	decode := func(res run.ToolResult) grepOutput {
		t.Helper()
		var out grepOutput
		if err := json.Unmarshal(res.Data, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// 1. Anchored regex + context lines + include filter.
	res, err := f.Grep(ctx, s, resource.GrepInput{
		Pattern:      `^func\s+Handle`,
		Include:      "*.go",
		ContextLines: 1,
	})
	if err != nil {
		t.Fatalf("grep regex failed: %v", err)
	}
	out := decode(res)
	if out.Count != 1 || out.FilesSearched != 1 || out.FilesMatched != 1 || out.Matches[0].Path != "src/alpha.go" || out.Matches[0].Line != 3 {
		t.Fatalf("unexpected regex grep output: %+v", out)
	}
	if len(out.Matches[0].Before) != 1 || len(out.Matches[0].After) != 1 || out.Matches[0].After[0] != "\t// TODO: optimize cache" {
		t.Fatalf("unexpected grep context lines: %+v", out.Matches[0])
	}

	// 2. Case-insensitive search across directory skips binary file and matches both text files.
	ignoreCase := false
	res, err = f.Grep(ctx, s, resource.GrepInput{
		Pattern:       "todo",
		Path:          "src",
		CaseSensitive: &ignoreCase,
	})
	if err != nil {
		t.Fatalf("grep case-insensitive failed: %v", err)
	}
	out = decode(res)
	if out.Count != 2 || out.FilesMatched != 2 || out.SkippedFiles != 1 {
		t.Fatalf("unexpected case-insensitive grep output: %+v", out)
	}

	// 3. Literal search escapes regex metacharacters cleanly.
	res, err = f.Grep(ctx, s, resource.GrepInput{
		Pattern: "a.b[0]+",
		Path:    "src/beta.txt",
		Literal: true,
	})
	if err != nil {
		t.Fatalf("grep literal failed: %v", err)
	}
	out = decode(res)
	if out.Count != 1 || out.Matches[0].Line != 2 {
		t.Fatalf("unexpected literal grep output: %+v", out)
	}

	// 4. Skill directory grep returns $MASS_SKILLS_DIR/... match paths.
	bindSkillPackage(t, f, &s, "rules", "# Rules\nTARGET_RULE_TOKEN\n", map[string]string{
		"notes.md": "No hit here\n",
	})
	res, err = f.Grep(ctx, s, resource.GrepInput{
		Pattern: "TARGET_RULE_TOKEN",
		Path:    "$MASS_SKILLS_DIR/rules",
	})
	if err != nil {
		t.Fatalf("grep skill failed: %v", err)
	}
	out = decode(res)
	if out.Count != 1 || out.Matches[0].Path != "$MASS_SKILLS_DIR/rules/SKILL.md" || out.Matches[0].Line != 2 {
		t.Fatalf("unexpected skill grep output: %+v", out)
	}

	// 5. Invalid regex fails cleanly with ErrInvalid.
	if _, err := f.Grep(ctx, s, resource.GrepInput{Pattern: "[invalid"}); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for bad regex, got %v", err)
	}
}

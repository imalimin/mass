package resource

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

func int64Ptr(v int64) *int64 { return &v }
func intPtr(v int) *int       { return &v }

func TestRangeDataFromReaderMatchesInMemory(t *testing.T) {
	ctx := context.Background()

	// Build a multi-line UTF-8 payload > 96 KiB where 3-byte runes straddle exact 32 KiB chunk boundaries.
	var multiLineBuf bytes.Buffer
	// Put a 3-byte rune '中' starting at byte 32767 so bytes 32767, 32768, 32769 straddle the 32 KiB boundary.
	multiLineBuf.WriteString(strings.Repeat("a", 32767))
	multiLineBuf.WriteString("中\n")
	for i := 2; i <= 400; i++ {
		fmt.Fprintf(&multiLineBuf, "line-%04d-中文内容-%s\n", i, strings.Repeat("x", 180))
	}
	multiLineUTF8 := multiLineBuf.Bytes()

	// Single-line UTF-8 payload > 96 KiB with multi-byte runes around PreviewBytes (64 KiB).
	singleLongUTF8 := []byte(strings.Repeat("汉", 40000)) // 120,000 bytes

	// Binary payload > 64 KiB.
	binaryPayload := make([]byte, 70<<10)
	for i := range binaryPayload {
		binaryPayload[i] = byte(i % 256)
	}

	// Valid UTF-8 containing a NUL byte.
	utf8WithNUL := []byte("line1\nhello\x00world\nline3")

	payloads := []struct {
		name string
		raw  []byte
	}{
		{name: "empty", raw: []byte{}},
		{name: "small_no_trailing_nl", raw: []byte("alpha\nbeta\ngamma")},
		{name: "small_trailing_nl", raw: []byte("alpha\nbeta\n")},
		{name: "utf8_with_nul", raw: utf8WithNUL},
		{name: "multiline_large_utf8", raw: multiLineUTF8},
		{name: "single_long_utf8", raw: singleLongUTF8},
		{name: "binary_large", raw: binaryPayload},
	}

	ranges := []struct {
		name         string
		r            *run.Range
		defaultLimit int64
	}{
		{name: "nil_default", r: nil, defaultLimit: PreviewBytes},
		{name: "nil_small_limit", r: nil, defaultLimit: 4096},
		{name: "byte_start", r: &run.Range{Offset: int64Ptr(0), Length: int64Ptr(128)}, defaultLimit: PreviewBytes},
		{name: "byte_mid_rune_or_mid", r: &run.Range{Offset: int64Ptr(1), Length: int64Ptr(64)}, defaultLimit: PreviewBytes},
		{name: "byte_cross_32k", r: &run.Range{Offset: int64Ptr(32760), Length: int64Ptr(512)}, defaultLimit: PreviewBytes},
		{name: "byte_full_preview", r: &run.Range{Offset: int64Ptr(0), Length: int64Ptr(PreviewBytes)}, defaultLimit: PreviewBytes},
		{name: "line_1_to_3", r: &run.Range{StartLine: intPtr(1), EndLine: intPtr(3)}, defaultLimit: PreviewBytes},
		{name: "line_2_to_2", r: &run.Range{StartLine: intPtr(2), EndLine: intPtr(2)}, defaultLimit: PreviewBytes},
		{name: "line_3_to_3_trailing_nl", r: &run.Range{StartLine: intPtr(3), EndLine: intPtr(3)}, defaultLimit: PreviewBytes},
		{name: "line_150_to_250", r: &run.Range{StartLine: intPtr(150), EndLine: intPtr(250)}, defaultLimit: PreviewBytes},
		{name: "line_1_to_400_capped", r: &run.Range{StartLine: intPtr(1), EndLine: intPtr(400)}, defaultLimit: PreviewBytes},
		{name: "line_out_of_range", r: &run.Range{StartLine: intPtr(999), EndLine: intPtr(1000)}, defaultLimit: PreviewBytes},
		{name: "invalid_both_ranges", r: &run.Range{Offset: int64Ptr(0), Length: int64Ptr(10), StartLine: intPtr(1), EndLine: intPtr(2)}, defaultLimit: PreviewBytes},
	}

	for _, p := range payloads {
		for _, tc := range ranges {
			t.Run(p.name+"/"+tc.name, func(t *testing.T) {
				want, wantErr := rangeDataWithLimit(p.raw, tc.r, tc.defaultLimit)
				got, gotErr := rangeDataFromReader(ctx, bytes.NewReader(p.raw), int64(len(p.raw)), tc.r, tc.defaultLimit)
				if (wantErr != nil) != (gotErr != nil) {
					t.Fatalf("error mismatch: got=%v want=%v", gotErr, wantErr)
				}
				if wantErr != nil {
					if !errors.Is(gotErr, wantErr) {
						t.Fatalf("error kind mismatch: got=%v want=%v", gotErr, wantErr)
					}
					return
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("rangeDataFromReader mismatch:\ngot:  %#v\nwant: %#v", got, want)
				}
			})
		}
	}

	// Verify offset == size (EOF byte read) matches in-memory implementation.
	for _, p := range payloads {
		r := &run.Range{Offset: int64Ptr(int64(len(p.raw))), Length: int64Ptr(16)}
		want, wantErr := rangeDataWithLimit(p.raw, r, PreviewBytes)
		got, gotErr := rangeDataFromReader(ctx, bytes.NewReader(p.raw), int64(len(p.raw)), r, PreviewBytes)
		if !errors.Is(gotErr, wantErr) || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s EOF byte read mismatch: got=(%#v,%v) want=(%#v,%v)", p.name, got, gotErr, want, wantErr)
		}
	}
}

type streamTestWorkspaceDir struct {
	root *os.Root
}

func (d streamTestWorkspaceDir) Root() *os.Root { return d.root }
func (d streamTestWorkspaceDir) Pack(context.Context, []string) (io.ReadCloser, storage.Manifest, error) {
	return nil, storage.Manifest{}, nil
}
func (d streamTestWorkspaceDir) Restore(context.Context, io.Reader, storage.Manifest) error {
	return nil
}
func (d streamTestWorkspaceDir) Clear(context.Context, []string) error { return nil }

type streamTestWorkspaces struct {
	dir string
}

func (w streamTestWorkspaces) With(_ context.Context, _, _ string, fn func(WorkspaceDir) error) error {
	root, err := os.OpenRoot(w.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return fn(streamTestWorkspaceDir{root: root})
}

func newStreamingTestFileService(t *testing.T) (*FileService, run.Snapshot, string) {
	t.Helper()
	root := t.TempDir()
	wsDir := filepath.Join(root, "ws")
	if err := os.MkdirAll(wsDir, 0700); err != nil {
		t.Fatal(err)
	}
	space := storage.NewShortID()
	session := storage.NewShortID()
	store := &ToolOutputStore{
		Root:          root,
		Prefix:        "mass",
		Blobs:         newCountingBlobs(),
		MaxSpillBytes: 8 << 20,
	}
	f := &FileService{
		Workspaces:  streamTestWorkspaces{dir: wsDir},
		ToolOutputs: store,
		Check:       func(context.Context, run.Snapshot) error { return nil },
	}
	snap := run.Snapshot{SpaceID: space, SessionID: session}
	return f, snap, wsDir
}

func TestStreamingGrepContextLongLinesAndValidation(t *testing.T) {
	ctx := context.Background()
	f, snap, wsDir := newStreamingTestFileService(t)

	type grepResp struct {
		Matches       []GrepMatch `json:"matches"`
		Count         int         `json:"count"`
		FilesSearched int         `json:"files_searched"`
		FilesMatched  int         `json:"files_matched"`
		SkippedFiles  int         `json:"skipped_files"`
		Truncated     bool        `json:"truncated"`
	}

	t.Run("context_lines_and_limit_across_large_file", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("NEEDLE_FIRST_LINE\n")
		for i := 2; i <= 1200; i++ {
			switch i {
			case 600:
				sb.WriteString("NEEDLE_MIDDLE_A\n")
			case 601:
				sb.WriteString("NEEDLE_MIDDLE_B\n")
			case 1200:
				sb.WriteString("NEEDLE_LAST_LINE\n")
			default:
				fmt.Fprintf(&sb, "filler-line-%04d-%s\n", i, strings.Repeat("z", 70))
			}
		}
		if err := os.WriteFile(filepath.Join(wsDir, "context.log"), []byte(sb.String()), 0600); err != nil {
			t.Fatal(err)
		}

		res, err := f.Grep(ctx, snap, GrepInput{
			Pattern:      "NEEDLE_",
			Path:         "context.log",
			ContextLines: 2,
		})
		if err != nil {
			t.Fatalf("Grep failed: %v", err)
		}
		var out grepResp
		if err := json.Unmarshal(res.Data, &out); err != nil {
			t.Fatal(err)
		}
		if out.Count != 4 || out.FilesSearched != 1 || out.FilesMatched != 1 || out.Truncated {
			t.Fatalf("unexpected grep summary: %+v", out)
		}
		// Line 1: no Before, 2 After.
		if out.Matches[0].Line != 1 || len(out.Matches[0].Before) != 0 || len(out.Matches[0].After) != 2 {
			t.Fatalf("unexpected first match context: %+v", out.Matches[0])
		}
		// Adjacent middle matches: lines 600 and 601 both have 2 Before and 2 After.
		if out.Matches[1].Line != 600 || len(out.Matches[1].Before) != 2 || len(out.Matches[1].After) != 2 || out.Matches[1].After[0] != "NEEDLE_MIDDLE_B" {
			t.Fatalf("unexpected line 600 match: %+v", out.Matches[1])
		}
		if out.Matches[2].Line != 601 || len(out.Matches[2].Before) != 2 || out.Matches[2].Before[1] != "NEEDLE_MIDDLE_A" || len(out.Matches[2].After) != 2 {
			t.Fatalf("unexpected line 601 match: %+v", out.Matches[2])
		}
		// Last line 1200: 2 Before, no After.
		if out.Matches[3].Line != 1200 || len(out.Matches[3].Before) != 2 || len(out.Matches[3].After) != 0 {
			t.Fatalf("unexpected last match: %+v", out.Matches[3])
		}

		// With Limit: 2, must stop and set Truncated=true while preserving exact context.
		resLim, err := f.Grep(ctx, snap, GrepInput{
			Pattern:      "NEEDLE_",
			Path:         "context.log",
			ContextLines: 2,
			Limit:        2,
		})
		if err != nil {
			t.Fatalf("Grep with limit failed: %v", err)
		}
		var outLim grepResp
		if err := json.Unmarshal(resLim.Data, &outLim); err != nil {
			t.Fatal(err)
		}
		if outLim.Count != 2 || !outLim.Truncated || !resLim.Truncated || resLim.Complete {
			t.Fatalf("expected 2 truncated matches, got %+v (res truncated=%v complete=%v)", outLim, resLim.Truncated, resLim.Complete)
		}
		if outLim.Matches[1].Line != 600 || len(outLim.Matches[1].After) != 2 {
			t.Fatalf("expected full after-context on limited match: %+v", outLim.Matches[1])
		}
	})

	t.Run("ultra_long_single_line_sliding_window", func(t *testing.T) {
		// Single line > 512 KiB (> maxGrepLineCollectBytes = 256 KiB).
		// Place one needle straddling the 256 KiB boundary and another near 500 KiB.
		prefix := strings.Repeat("测", 87380) // 262,140 bytes (4 bytes shy of 256 KiB)
		boundaryNeedle := "BOUNDARY_TOKEN_中文_OK"
		middle := strings.Repeat("a", 250<<10)
		tailNeedle := "DEEP_TAIL_NEEDLE_999"
		line := prefix + boundaryNeedle + middle + tailNeedle + "\n"
		if err := os.WriteFile(filepath.Join(wsDir, "minified.json"), []byte(line), 0600); err != nil {
			t.Fatal(err)
		}

		for _, pat := range []string{boundaryNeedle, tailNeedle} {
			res, err := f.Grep(ctx, snap, GrepInput{
				Pattern: pat,
				Path:    "minified.json",
				Literal: true,
			})
			if err != nil {
				t.Fatalf("Grep(%s) failed: %v", pat, err)
			}
			var out grepResp
			if err := json.Unmarshal(res.Data, &out); err != nil {
				t.Fatal(err)
			}
			if out.Count != 1 || out.Matches[0].Line != 1 {
				t.Fatalf("Grep(%s) expected 1 match on line 1, got %+v", pat, out)
			}
			if !utf8.ValidString(out.Matches[0].Text) || len(out.Matches[0].Text) > maxGrepLineBytes+len("…") || !strings.HasSuffix(out.Matches[0].Text, "…") {
				t.Fatalf("unexpected truncated preview len=%d valid=%v", len(out.Matches[0].Text), utf8.ValidString(out.Matches[0].Text))
			}
		}
	})

	t.Run("late_nul_and_invalid_utf8_skipped_even_after_early_limit", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			suffix []byte
		}{
			{name: "late_nul.txt", suffix: []byte{0x00, 'x', '\n'}},
			{name: "late_bad_utf8.txt", suffix: []byte{0xff, 0xfe, '\n'}},
		} {
			var b bytes.Buffer
			b.WriteString("EARLY_HIT_1\nEARLY_HIT_2\n")
			b.WriteString(strings.Repeat("valid-line\n", 10000)) // ~110 KiB
			b.Write(tc.suffix)
			if err := os.WriteFile(filepath.Join(wsDir, tc.name), b.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}

			res, err := f.Grep(ctx, snap, GrepInput{
				Pattern: "EARLY_HIT",
				Path:    tc.name,
				Limit:   1,
			})
			if err != nil {
				t.Fatalf("Grep(%s) failed: %v", tc.name, err)
			}
			var out grepResp
			if err := json.Unmarshal(res.Data, &out); err != nil {
				t.Fatal(err)
			}
			if out.SkippedFiles != 1 || out.Count != 0 || out.FilesSearched != 0 || out.Truncated {
				t.Fatalf("expected %s skipped cleanly with 0 matches, got %+v", tc.name, out)
			}
		}
	})

	t.Run("spilled_file_streaming_read_and_grep", func(t *testing.T) {
		var sb strings.Builder
		const totalLines = 20000
		for i := 1; i <= totalLines; i++ {
			if i == 19995 {
				fmt.Fprintf(&sb, "row=%05d status=TARGET_FOUND payload=%s\n", i, strings.Repeat("p", 32))
			} else {
				fmt.Fprintf(&sb, "row=%05d status=ok payload=%s\n", i, strings.Repeat("p", 32))
			}
		}
		sp, err := f.ToolOutputs.SaveBytes(ctx, snap.SpaceID, snap.SessionID, "call-stream", "stdout", []byte(sb.String()), false)
		if err != nil {
			t.Fatalf("SaveBytes failed: %v", err)
		}
		ref := "$" + run.SessionDirEnv + "/" + sp.Path

		readRes, err := f.Read(ctx, snap, ReadFileInput{
			Path:  ref,
			Range: &run.Range{StartLine: intPtr(19994), EndLine: intPtr(19996)},
		})
		if err != nil {
			t.Fatalf("Read spilled file failed: %v", err)
		}
		var readOut struct {
			Content    string `json:"content"`
			TotalLines int    `json:"total_lines"`
			Encoding   string `json:"encoding"`
		}
		if err := json.Unmarshal(readRes.Data, &readOut); err != nil {
			t.Fatal(err)
		}
		if readOut.Encoding != "utf-8" || readOut.TotalLines != totalLines || !strings.Contains(readOut.Content, "TARGET_FOUND") {
			t.Fatalf("unexpected spilled read result: encoding=%q total_lines=%d content=%q", readOut.Encoding, readOut.TotalLines, readOut.Content)
		}

		grepRes, err := f.Grep(ctx, snap, GrepInput{
			Pattern:      "TARGET_FOUND",
			Path:         ref,
			ContextLines: 1,
		})
		if err != nil {
			t.Fatalf("Grep spilled file failed: %v", err)
		}
		var grepOut grepResp
		if err := json.Unmarshal(grepRes.Data, &grepOut); err != nil {
			t.Fatal(err)
		}
		if grepOut.Count != 1 || grepOut.Matches[0].Line != 19995 || len(grepOut.Matches[0].Before) != 1 || len(grepOut.Matches[0].After) != 1 {
			t.Fatalf("unexpected spilled grep result: %+v", grepOut)
		}
	})
}

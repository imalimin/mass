package core

import (
	"bytes"
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestMarkdownOutlineExtractionAndRangeParity(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("# Main Title\n\n")
	sb.WriteString("```python\n# not a heading inside code fence\n## also not a heading\n```\n\n")
	sb.WriteString("~~~bash\n# tilde fence comment\n~~~\n\n")
	sb.WriteString("## Section One ##\n")
	sb.WriteString(strings.Repeat("alpha content line for padding preview limit\n", 180))
	sb.WriteString("### Sub Heading\n")
	sb.WriteString("#### Level Four Ignored\n")
	sb.WriteString("## Tail Section\nfinal line\n")
	raw := []byte(sb.String())

	wantOutline := []string{
		"L1: # Main Title",
		"L12: ## Section One",
		"L193: ### Sub Heading",
		"L195: ## Tail Section",
	}

	opts := RangeOptions{
		DefaultLimit:           DefaultUnrangedReadBytes,
		MaxPreviewBytes:        DefaultPreviewBytes,
		IncludeMarkdownOutline: true,
	}
	streamRes, err := ReadRangeFromReader(context.Background(), bytes.NewReader(raw), int64(len(raw)), nil, opts)
	if err != nil {
		t.Fatalf("ReadRangeFromReader: %v", err)
	}
	memRes, err := ReadRangeBytes(raw, nil, opts)
	if err != nil {
		t.Fatalf("ReadRangeBytes: %v", err)
	}
	if !reflect.DeepEqual(streamRes, memRes) {
		t.Fatalf("streaming vs in-memory mismatch:\nstream=%+v\nmem=%+v", streamRes, memRes)
	}
	if !streamRes.Truncated || streamRes.Complete {
		t.Fatalf("expected truncated preview, got truncated=%v complete=%v", streamRes.Truncated, streamRes.Complete)
	}
	if streamRes.Length > DefaultUnrangedReadBytes {
		t.Fatalf("preview length %d exceeded DefaultUnrangedReadBytes %d", streamRes.Length, DefaultUnrangedReadBytes)
	}
	if !reflect.DeepEqual(streamRes.Outline, wantOutline) {
		t.Fatalf("outline = %#v, want %#v", streamRes.Outline, wantOutline)
	}

	// Small complete Markdown file must NOT include redundant outline.
	small := []byte("# Small\n## Sub\nhello\n")
	smallRes, err := ReadRangeFromReader(context.Background(), bytes.NewReader(small), int64(len(small)), nil, opts)
	if err != nil {
		t.Fatalf("small ReadRangeFromReader: %v", err)
	}
	if !smallRes.Complete || len(smallRes.Outline) != 0 {
		t.Fatalf("complete file should omit outline: complete=%v outline=%v", smallRes.Complete, smallRes.Outline)
	}

	if !IsMarkdownPath("docs/README.MD") || !IsMarkdownPath("$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md") || IsMarkdownPath("main.go") {
		t.Fatal("unexpected IsMarkdownPath result")
	}
}

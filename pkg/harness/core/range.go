package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultPreviewBytes is the standard upper bound for a single file preview or range read.
	DefaultPreviewBytes = 64 << 10
	// DefaultUnrangedReadBytes caps read_file previews when no explicit range is provided.
	DefaultUnrangedReadBytes = 6 << 10
	// DefaultOutlineMaxEntries caps the number of Markdown headings returned in an automatic outline.
	DefaultOutlineMaxEntries = 60
	// DefaultOutlineMaxBytes caps total bytes of Markdown outline entries returned on truncated reads.
	DefaultOutlineMaxBytes = 2048
	// DefaultOutlineMaxScanBytes caps the file size eligible for full-file outline scanning in stop-early hosts.
	DefaultOutlineMaxScanBytes = 2 << 20
	// DefaultMaxLineSpan is the default maximum line span (EndLine - StartLine) allowed in a single line-range read.
	DefaultMaxLineSpan = 1000
	// DefaultRangeScanBytes caps how many bytes a stop-early range read may scan when searching for a start line.
	DefaultRangeScanBytes = 64 << 20
)

// ContextReader checks context cancellation before every Read call.
type ContextReader struct {
	Context context.Context
	Reader  io.Reader
}

func (r ContextReader) Read(p []byte) (int, error) {
	if r.Context != nil {
		if err := r.Context.Err(); err != nil {
			return 0, err
		}
	}
	return r.Reader.Read(p)
}

// UTF8StreamValidator incrementally validates UTF-8 across arbitrary chunk boundaries.
type UTF8StreamValidator struct {
	carry [3]byte
	n     int
	bad   bool
}

// Write feeds the next byte chunk into the validator.
func (v *UTF8StreamValidator) Write(p []byte) {
	if v.bad || len(p) == 0 {
		return
	}
	combined := p
	if v.n > 0 {
		buf := make([]byte, v.n+len(p))
		copy(buf, v.carry[:v.n])
		copy(buf[v.n:], p)
		combined = buf
		v.n = 0
	}
	tail := 0
	for i := 1; i <= 3 && i <= len(combined); i++ {
		if utf8.RuneStart(combined[len(combined)-i]) {
			r, sz := utf8.DecodeRune(combined[len(combined)-i:])
			if r == utf8.RuneError && sz == 1 && !utf8.FullRune(combined[len(combined)-i:]) {
				tail = i
			}
			break
		}
	}
	if !utf8.Valid(combined[:len(combined)-tail]) {
		v.bad = true
		return
	}
	if tail > 0 {
		v.n = copy(v.carry[:], combined[len(combined)-tail:])
	}
}

// Bad reports whether an invalid UTF-8 sequence has already been observed.
func (v *UTF8StreamValidator) Bad() bool {
	return v.bad
}

// Valid reports whether all bytes written so far form valid UTF-8 with no trailing incomplete rune.
func (v *UTF8StreamValidator) Valid() bool {
	return !v.bad && (v.n == 0 || utf8.Valid(v.carry[:v.n]))
}

// RangeOptions configures bounded streaming range extraction.
type RangeOptions struct {
	// DefaultLimit is the cap when Range is nil (defaults to MaxPreviewBytes).
	DefaultLimit int64
	// MaxPreviewBytes is the maximum slice length returned for any request (defaults to DefaultPreviewBytes).
	MaxPreviewBytes int64
	// MaxLineSpan limits EndLine - StartLine; 0 uses DefaultMaxLineSpan, <0 disables the line-count cap.
	MaxLineSpan int
	// RequireExactSize verifies that the stream delivers exactly `size` bytes (returns ErrConflict otherwise).
	RequireExactSize bool
	// StopEarly halts streaming as soon as the requested slice has been captured (or capped).
	// When true, SHA256 is computed over the scanned/extracted bytes rather than forcing a full-file scan.
	StopEarly bool
	// MaxScanBytes limits total bytes scanned when StopEarly is true (0 uses DefaultRangeScanBytes when StopEarly).
	MaxScanBytes int64
	// IncludeMarkdownOutline extracts a compact Markdown heading outline (levels 1-3 with 1-based line numbers)
	// when the returned slice is truncated.
	IncludeMarkdownOutline bool
}

// RangeResult holds the bounded slice and metadata produced by ReadRangeFromReader or ReadRangeBytes.
type RangeResult struct {
	Content          string
	Encoding         string // "utf-8" or "base64"
	Offset           int64
	Length           int64
	Size             int64
	SHA256           string
	Truncated        bool
	Complete         bool
	IsText           bool
	TotalLines       int
	HasNext          bool
	NextOffset       int64
	StartLine        int
	EndLine          int
	Outline          []string
	OutlineTruncated bool
}

// ToMap formats RangeResult into the canonical MASS range payload map.
func (r RangeResult) ToMap() map[string]any {
	out := map[string]any{
		"content":        r.Content,
		"encoding":       r.Encoding,
		"offset":         r.Offset,
		"length":         r.Length,
		"size":           int(r.Size),
		"sha256":         r.SHA256,
		"truncated":      r.Truncated,
		"complete":       r.Complete,
		"parser_version": "mass-range-v1",
	}
	if r.IsText {
		out["total_lines"] = r.TotalLines
	}
	if r.HasNext {
		out["next_offset"] = r.NextOffset
	}
	if len(r.Outline) > 0 {
		out["outline"] = r.Outline
		if r.OutlineTruncated {
			out["outline_truncated"] = true
		}
	}
	return out
}

// ReadRangeFromReader streams src in fixed 32 KiB chunks to extract the requested
// byte or line range (bounded by MaxPreviewBytes) without loading the entire file into memory.
func ReadRangeFromReader(ctx context.Context, src io.Reader, size int64, r *Range, opts RangeOptions) (RangeResult, error) {
	maxPreview := opts.MaxPreviewBytes
	if maxPreview <= 0 {
		maxPreview = DefaultPreviewBytes
	}
	defaultLimit := opts.DefaultLimit
	if defaultLimit <= 0 || defaultLimit > maxPreview {
		defaultLimit = maxPreview
	}
	capLimit := maxPreview
	if r == nil {
		capLimit = defaultLimit
	}
	maxLineSpan := opts.MaxLineSpan
	if maxLineSpan == 0 {
		maxLineSpan = DefaultMaxLineSpan
	}

	var byteRange, lineRange bool
	var start, end int64 = 0, size
	var wantStartLine, wantEndLine int
	if r != nil {
		byteRange = r.Offset != nil || r.Length != nil
		lineRange = r.StartLine != nil || r.EndLine != nil
		if byteRange == lineRange {
			return RangeResult{}, ErrInvalid
		}
		if byteRange {
			if r.Offset == nil || r.Length == nil || *r.Offset < 0 || *r.Length < 1 || *r.Length > maxPreview || *r.Offset > size {
				return RangeResult{}, ErrInvalid
			}
			start = *r.Offset
			end = start + min(*r.Length, size-start)
		}
		if lineRange {
			if r.StartLine == nil || r.EndLine == nil || *r.StartLine < 1 || *r.EndLine < *r.StartLine {
				return RangeResult{}, ErrInvalid
			}
			if maxLineSpan > 0 && *r.EndLine-*r.StartLine > maxLineSpan {
				return RangeResult{}, ErrInvalid
			}
			wantStartLine, wantEndLine = *r.StartLine, *r.EndLine
			start = -1
			end = size
		}
	}

	capped := false
	if !lineRange {
		if end-start > capLimit {
			capped = true
			end = start + capLimit
		}
	}

	partCap := int(capLimit)
	if !lineRange && end-start < int64(partCap) {
		partCap = int(end - start)
	}
	if size < int64(partCap) {
		partCap = int(size)
	}
	if partCap < 0 {
		partCap = 0
	}
	part := make([]byte, 0, partCap)

	h := sha256.New()
	var utf8Check UTF8StreamValidator
	hasNUL := false
	newlines := 0
	var lastByte byte
	var totalRead int64
	var outline *markdownOutlineCollector
	if opts.IncludeMarkdownOutline {
		outline = newMarkdownOutlineCollector(DefaultOutlineMaxEntries, DefaultOutlineMaxBytes)
	}

	line := 1
	actualEndLine := 0
	lineDone := false
	stoppedEarly := false

	readCap := size + 1
	maxScan := opts.MaxScanBytes
	if opts.StopEarly {
		if maxScan <= 0 {
			maxScan = DefaultRangeScanBytes
		}
		if readCap > maxScan+1 {
			readCap = maxScan + 1
		}
	}

	reader := io.LimitReader(ContextReader{Context: ctx, Reader: src}, readCap)
	var buf [32 << 10]byte
	for {
		n, readErr := reader.Read(buf[:])
		if n > 0 {
			chunk := buf[:n]
			pos := totalRead
			totalRead += int64(n)
			if opts.RequireExactSize && totalRead > size {
				return RangeResult{}, ErrConflict
			}
			if opts.StopEarly && totalRead > maxScan {
				return RangeResult{}, ErrFileTooLarge
			}

			_, _ = h.Write(chunk)
			utf8Check.Write(chunk)
			if !hasNUL && bytes.IndexByte(chunk, 0) >= 0 {
				hasNUL = true
			}
			if outline != nil && !hasNUL {
				outline.Write(chunk)
			}
			newlines += bytes.Count(chunk, []byte{'\n'})
			lastByte = chunk[n-1]

			if !lineRange {
				if pos < end && pos+int64(n) > start {
					lo := max(int64(0), start-pos)
					hi := min(int64(n), end-pos)
					part = append(part, chunk[lo:hi]...)
				}
				if opts.StopEarly && totalRead >= end {
					stoppedEarly = totalRead < size
					break
				}
			} else if !lineDone {
				for i := 0; i < n; {
					if start < 0 {
						if line == wantStartLine {
							start = pos + int64(i)
						} else {
							idx := bytes.IndexByte(chunk[i:], '\n')
							if idx < 0 {
								break
							}
							line++
							i += idx + 1
							continue
						}
					}
					idx := bytes.IndexByte(chunk[i:], '\n')
					segEnd := n
					if idx >= 0 {
						segEnd = i + idx + 1
					}
					if int64(len(part)) < capLimit {
						want := int(min(int64(segEnd-i), capLimit-int64(len(part))))
						part = append(part, chunk[i:i+want]...)
						if want > 0 {
							actualEndLine = line
						}
					}
					if int64(len(part)) >= capLimit && opts.StopEarly {
						if idx < 0 || line < wantEndLine || int64(segEnd-i) > capLimit {
							capped = true
						}
						end = start + int64(len(part))
						lineDone = true
						stoppedEarly = totalRead < size || i < n
						break
					}
					if idx < 0 {
						break
					}
					if line == wantEndLine {
						end = pos + int64(segEnd)
						actualEndLine = line
						lineDone = true
						break
					}
					line++
					i = segEnd
				}
				if opts.StopEarly && lineDone {
					stoppedEarly = totalRead < size
					break
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return RangeResult{}, readErr
		}
	}
	if opts.RequireExactSize && totalRead != size {
		return RangeResult{}, ErrConflict
	}

	text := utf8Check.Valid()
	if stoppedEarly && !utf8Check.Bad() {
		// Stopped mid-stream before EOF: carry bytes may hold a split multi-byte rune at the chunk tail.
		text = true
	}
	if lineRange {
		if !text {
			return RangeResult{}, ErrInvalid
		}
		if line == wantStartLine && start < 0 {
			start = totalRead
			end = totalRead
		}
		if start < 0 {
			return RangeResult{}, ErrInvalid
		}
		if !lineDone {
			end = totalRead
		}
		if end-start > capLimit {
			capped = true
			end = start + capLimit
		}
	}

	encoding := "utf-8"
	if text {
		if !utf8.Valid(part) {
			if (capped || stoppedEarly) && (start == size || (len(part) > 0 && utf8.RuneStart(part[0]))) {
				for len(part) > 0 && !utf8.Valid(part) {
					part = part[:len(part)-1]
					end--
				}
			} else {
				encoding = "base64"
			}
		}
	} else {
		encoding = "base64"
	}

	content := string(part)
	if encoding == "base64" {
		content = base64.StdEncoding.EncodeToString(part)
	}

	var digest string
	if opts.StopEarly {
		sum := sha256.Sum256(part)
		digest = hex.EncodeToString(sum[:])
	} else {
		digest = hex.EncodeToString(h.Sum(nil))
	}

	complete := start == 0 && end == size && !capped
	if lineRange && opts.StopEarly {
		complete = !capped
	}

	res := RangeResult{
		Content:   content,
		Encoding:  encoding,
		Offset:    start,
		Length:    end - start,
		Size:      size,
		SHA256:    digest,
		Truncated: !complete,
		Complete:  complete,
		IsText:    text,
		StartLine: wantStartLine,
		EndLine:   actualEndLine,
	}
	if text {
		totalLines := 0
		if totalRead > 0 && !hasNUL {
			totalLines = newlines
			if lastByte != '\n' {
				totalLines++
			}
		}
		res.TotalLines = totalLines
	}
	if !complete && end < size {
		res.HasNext = true
		res.NextOffset = end
	}
	if outline != nil && text && !hasNUL && !complete {
		entries, outTrunc := outline.Finish()
		if len(entries) > 0 {
			res.Outline = entries
			res.OutlineTruncated = outTrunc
		}
	}
	return res, nil
}

// ReadRangeBytes extracts a bounded byte or line range from an in-memory slice.
func ReadRangeBytes(raw []byte, r *Range, opts RangeOptions) (RangeResult, error) {
	maxPreview := opts.MaxPreviewBytes
	if maxPreview <= 0 {
		maxPreview = DefaultPreviewBytes
	}
	defaultLimit := opts.DefaultLimit
	if defaultLimit <= 0 || defaultLimit > maxPreview {
		defaultLimit = maxPreview
	}
	maxLineSpan := opts.MaxLineSpan
	if maxLineSpan == 0 {
		maxLineSpan = DefaultMaxLineSpan
	}

	start, end := int64(0), int64(len(raw))
	text := utf8.Valid(raw)
	wantStartLine := 0
	actualEndLine := 0
	if r != nil {
		byteRange := r.Offset != nil || r.Length != nil
		lineRange := r.StartLine != nil || r.EndLine != nil
		if byteRange == lineRange {
			return RangeResult{}, ErrInvalid
		}
		if byteRange {
			if r.Offset == nil || r.Length == nil || *r.Offset < 0 || *r.Length < 1 || *r.Length > maxPreview || *r.Offset > int64(len(raw)) {
				return RangeResult{}, ErrInvalid
			}
			start = *r.Offset
			end = start + min(*r.Length, int64(len(raw))-start)
		}
		if lineRange {
			if !text || r.StartLine == nil || r.EndLine == nil || *r.StartLine < 1 || *r.EndLine < *r.StartLine {
				return RangeResult{}, ErrInvalid
			}
			if maxLineSpan > 0 && *r.EndLine-*r.StartLine > maxLineSpan {
				return RangeResult{}, ErrInvalid
			}
			wantStartLine = *r.StartLine
			line := 1
			start = -1
			end = int64(len(raw))
			for i := 0; i <= len(raw); i++ {
				if line == *r.StartLine && start < 0 {
					start = int64(i)
				}
				if i == len(raw) {
					break
				}
				if raw[i] == '\n' {
					if line >= *r.StartLine && line <= *r.EndLine {
						actualEndLine = line
					}
					if line == *r.EndLine {
						end = int64(i + 1)
						break
					}
					line++
				}
			}
			if start < 0 {
				return RangeResult{}, ErrInvalid
			}
			if actualEndLine == 0 && end > start {
				actualEndLine = line
			}
		}
	}
	capLimit := maxPreview
	if r == nil {
		capLimit = defaultLimit
	}
	capped := end-start > capLimit
	if capped {
		end = start + capLimit
	}
	part := raw[start:end]
	encoding := "utf-8"
	if text {
		// A byte range cutting a code point is represented explicitly as bytes.
		if !utf8.Valid(part) {
			if capped && (start == int64(len(raw)) || utf8.RuneStart(raw[start])) {
				for len(part) > 0 && !utf8.Valid(part) {
					part = part[:len(part)-1]
					end--
				}
			} else {
				encoding = "base64"
			}
		}
	} else {
		encoding = "base64"
	}
	content := string(part)
	if encoding == "base64" {
		content = base64.StdEncoding.EncodeToString(part)
	}
	sum := sha256.Sum256(raw)
	complete := start == 0 && end == int64(len(raw))
	res := RangeResult{
		Content:   content,
		Encoding:  encoding,
		Offset:    start,
		Length:    end - start,
		Size:      int64(len(raw)),
		SHA256:    hex.EncodeToString(sum[:]),
		Truncated: !complete,
		Complete:  complete,
		IsText:    text,
		StartLine: wantStartLine,
		EndLine:   actualEndLine,
	}
	if text {
		res.TotalLines = countTextLines(raw)
	}
	if !complete && end < int64(len(raw)) {
		res.HasNext = true
		res.NextOffset = end
	}
	if opts.IncludeMarkdownOutline && text && bytes.IndexByte(raw, 0) < 0 && !complete {
		entries, outTrunc := ExtractMarkdownOutline(raw, DefaultOutlineMaxEntries, DefaultOutlineMaxBytes)
		if len(entries) > 0 {
			res.Outline = entries
			res.OutlineTruncated = outTrunc
		}
	}
	return res, nil
}

func countTextLines(raw []byte) int {
	if len(raw) == 0 || bytes.IndexByte(raw, 0) >= 0 {
		return 0
	}
	n := bytes.Count(raw, []byte{'\n'})
	if raw[len(raw)-1] != '\n' {
		n++
	}
	return n
}

// IsMarkdownPath reports whether p points to a Markdown document (.md / .markdown).
func IsMarkdownPath(p string) bool {
	trimmed := strings.TrimSpace(p)
	lower := strings.ToLower(trimmed)
	return strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".markdown")
}

// ExtractMarkdownOutline extracts ATX Markdown headings (levels 1-3) with 1-based
// line numbers while ignoring headings inside fenced code blocks.
func ExtractMarkdownOutline(raw []byte, maxEntries, maxBytes int) ([]string, bool) {
	c := newMarkdownOutlineCollector(maxEntries, maxBytes)
	c.Write(raw)
	return c.Finish()
}

type markdownOutlineCollector struct {
	maxEntries int
	maxBytes   int
	lineNum    int
	inFence    bool
	fenceChar  byte
	fenceLen   int
	lineBuf    []byte
	lineFull   bool
	entries    []string
	usedBytes  int
	truncated  bool
	finished   bool
}

func newMarkdownOutlineCollector(maxEntries, maxBytes int) *markdownOutlineCollector {
	if maxEntries <= 0 {
		maxEntries = DefaultOutlineMaxEntries
	}
	if maxBytes <= 0 {
		maxBytes = DefaultOutlineMaxBytes
	}
	return &markdownOutlineCollector{
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		lineNum:    1,
		lineBuf:    make([]byte, 0, 256),
	}
}

func (c *markdownOutlineCollector) Write(chunk []byte) {
	if c.truncated || len(chunk) == 0 {
		return
	}
	const maxLineCapture = 256
	for len(chunk) > 0 {
		idx := bytes.IndexByte(chunk, '\n')
		var seg []byte
		if idx >= 0 {
			seg = chunk[:idx]
			chunk = chunk[idx+1:]
		} else {
			seg = chunk
			chunk = nil
		}
		if !c.lineFull && len(seg) > 0 {
			rem := maxLineCapture - len(c.lineBuf)
			if len(seg) >= rem {
				c.lineBuf = append(c.lineBuf, seg[:rem]...)
				c.lineFull = true
			} else {
				c.lineBuf = append(c.lineBuf, seg...)
			}
		}
		if idx >= 0 {
			c.processLine(c.lineBuf)
			c.lineBuf = c.lineBuf[:0]
			c.lineFull = false
			c.lineNum++
			if c.truncated {
				return
			}
		}
	}
}

func (c *markdownOutlineCollector) Finish() ([]string, bool) {
	if !c.finished {
		c.finished = true
		if !c.truncated && len(c.lineBuf) > 0 {
			c.processLine(c.lineBuf)
			c.lineBuf = c.lineBuf[:0]
		}
	}
	return c.entries, c.truncated
}

func (c *markdownOutlineCollector) processLine(raw []byte) {
	line := strings.TrimSuffix(string(raw), "\r")
	// Count up to 3 leading spaces per CommonMark.
	spaces := 0
	for spaces < len(line) && spaces < 4 && line[spaces] == ' ' {
		spaces++
	}
	if spaces >= 4 {
		return
	}
	rest := line[spaces:]
	if len(rest) >= 3 && (rest[0] == '`' || rest[0] == '~') {
		ch := rest[0]
		n := 0
		for n < len(rest) && rest[n] == ch {
			n++
		}
		if n >= 3 {
			if !c.inFence {
				if ch == '`' && strings.ContainsRune(rest[n:], '`') {
					// Backtick info strings cannot contain backticks.
				} else {
					c.inFence = true
					c.fenceChar = ch
					c.fenceLen = n
					return
				}
			} else if ch == c.fenceChar && n >= c.fenceLen && strings.TrimSpace(rest[n:]) == "" {
				c.inFence = false
				c.fenceChar = 0
				c.fenceLen = 0
				return
			}
		}
	}
	if c.inFence || len(rest) < 2 || rest[0] != '#' {
		return
	}
	hashes := 0
	for hashes < len(rest) && hashes < 4 && rest[hashes] == '#' {
		hashes++
	}
	if hashes < 1 || hashes > 3 || hashes >= len(rest) || (rest[hashes] != ' ' && rest[hashes] != '\t') {
		return
	}
	title := strings.TrimSpace(rest[hashes:])
	// Strip optional closing ATX hashes preceded by whitespace.
	if trimmed := strings.TrimRight(title, "#"); len(trimmed) < len(title) && (trimmed == "" || trimmed[len(trimmed)-1] == ' ' || trimmed[len(trimmed)-1] == '\t') {
		title = strings.TrimSpace(trimmed)
	}
	if title == "" {
		return
	}
	if len(title) > 120 {
		title = TruncateUTF8Prefix(title, 120) + "…"
	}
	entry := fmt.Sprintf("L%d: %s %s", c.lineNum, rest[:hashes], title)
	if len(c.entries) >= c.maxEntries || (len(c.entries) > 0 && c.usedBytes+len(entry)+4 > c.maxBytes) {
		c.truncated = true
		return
	}
	c.entries = append(c.entries, entry)
	c.usedBytes += len(entry) + 4
}

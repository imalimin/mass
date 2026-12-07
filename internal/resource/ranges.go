package resource

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"unicode/utf8"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

const PreviewBytes = 64 << 10

type utf8StreamValidator struct {
	carry [3]byte
	n     int
	bad   bool
}

func (v *utf8StreamValidator) Write(p []byte) {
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

func (v *utf8StreamValidator) Valid() bool {
	return !v.bad && (v.n == 0 || utf8.Valid(v.carry[:v.n]))
}

// rangeDataFromReader streams src in bounded 32 KiB chunks to compute SHA-256,
// UTF-8 validity, line count, and the requested byte/line slice (at most
// PreviewBytes) without loading the entire file into the Go heap.
func rangeDataFromReader(ctx context.Context, src io.Reader, size int64, r *run.Range, defaultLimit int64) (map[string]any, error) {
	if defaultLimit <= 0 || defaultLimit > PreviewBytes {
		defaultLimit = PreviewBytes
	}
	capLimit := int64(PreviewBytes)
	if r == nil {
		capLimit = defaultLimit
	}

	var byteRange, lineRange bool
	var start, end int64 = 0, size
	var wantStartLine, wantEndLine int
	if r != nil {
		byteRange = r.Offset != nil || r.Length != nil
		lineRange = r.StartLine != nil || r.EndLine != nil
		if byteRange == lineRange {
			return nil, storage.ErrInvalid
		}
		if byteRange {
			if r.Offset == nil || r.Length == nil || *r.Offset < 0 || *r.Length < 1 || *r.Length > PreviewBytes || *r.Offset > size {
				return nil, storage.ErrInvalid
			}
			start = *r.Offset
			end = start + min(*r.Length, size-start)
		}
		if lineRange {
			if r.StartLine == nil || r.EndLine == nil || *r.StartLine < 1 || *r.EndLine < *r.StartLine || *r.EndLine-*r.StartLine > 1000 {
				return nil, storage.ErrInvalid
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
	var utf8Check utf8StreamValidator
	hasNUL := false
	newlines := 0
	var lastByte byte
	var totalRead int64

	line := 1
	lineDone := false

	reader := io.LimitReader(storage.ContextReader{Context: ctx, Reader: src}, size+1)
	var buf [32 << 10]byte
	for {
		n, readErr := reader.Read(buf[:])
		if n > 0 {
			chunk := buf[:n]
			pos := totalRead
			totalRead += int64(n)
			if totalRead > size {
				return nil, storage.ErrConflict
			}

			_, _ = h.Write(chunk)
			utf8Check.Write(chunk)
			if !hasNUL && bytes.IndexByte(chunk, 0) >= 0 {
				hasNUL = true
			}
			newlines += bytes.Count(chunk, []byte{'\n'})
			lastByte = chunk[n-1]

			if !lineRange {
				if pos < end && pos+int64(n) > start {
					lo := max(int64(0), start-pos)
					hi := min(int64(n), end-pos)
					part = append(part, chunk[lo:hi]...)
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
					}
					if idx < 0 {
						break
					}
					if line == wantEndLine {
						end = pos + int64(segEnd)
						lineDone = true
						break
					}
					line++
					i = segEnd
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	if totalRead != size {
		return nil, storage.ErrConflict
	}

	text := utf8Check.Valid()
	if lineRange {
		if !text {
			return nil, storage.ErrInvalid
		}
		if line == wantStartLine && start < 0 {
			start = size
			end = size
		}
		if start < 0 {
			return nil, storage.ErrInvalid
		}
		if !lineDone {
			end = size
		}
		if end-start > capLimit {
			capped = true
			end = start + capLimit
		}
	}

	encoding := "utf-8"
	if text {
		if !utf8.Valid(part) {
			if capped && (start == size || (len(part) > 0 && utf8.RuneStart(part[0]))) {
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
	complete := start == 0 && end == size
	out := map[string]any{
		"content":        content,
		"encoding":       encoding,
		"offset":         start,
		"length":         end - start,
		"size":           int(size),
		"sha256":         hex.EncodeToString(h.Sum(nil)),
		"truncated":      !complete,
		"complete":       complete,
		"parser_version": "mass-range-v1",
	}
	if text {
		totalLines := 0
		if size > 0 && !hasNUL {
			totalLines = newlines
			if lastByte != '\n' {
				totalLines++
			}
		}
		out["total_lines"] = totalLines
	}
	if !complete && end < size {
		out["next_offset"] = end
	}
	return out, nil
}

// Ranges describe complete source bytes; a bounded view never masquerades as the full source.
func rangeData(raw []byte, r *run.Range) (map[string]any, error) {
	return rangeDataWithLimit(raw, r, PreviewBytes)
}

func rangeDataWithLimit(raw []byte, r *run.Range, defaultLimit int64) (map[string]any, error) {
	if defaultLimit <= 0 || defaultLimit > PreviewBytes {
		defaultLimit = PreviewBytes
	}
	start, end := int64(0), int64(len(raw))
	text := utf8.Valid(raw)
	if r != nil {
		byteRange := r.Offset != nil || r.Length != nil
		lineRange := r.StartLine != nil || r.EndLine != nil
		if byteRange == lineRange {
			return nil, storage.ErrInvalid
		}
		if byteRange {
			if r.Offset == nil || r.Length == nil || *r.Offset < 0 || *r.Length < 1 || *r.Length > PreviewBytes || *r.Offset > int64(len(raw)) {
				return nil, storage.ErrInvalid
			}
			start = *r.Offset
			end = start + min(*r.Length, int64(len(raw))-start)
		}
		if lineRange {
			if !text || r.StartLine == nil || r.EndLine == nil || *r.StartLine < 1 || *r.EndLine < *r.StartLine || *r.EndLine-*r.StartLine > 1000 {
				return nil, storage.ErrInvalid
			}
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
					if line == *r.EndLine {
						end = int64(i + 1)
						break
					}
					line++
				}
			}
			if start < 0 {
				return nil, storage.ErrInvalid
			}
		}
	}
	capLimit := int64(PreviewBytes)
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
	complete := start == 0 && end == int64(len(raw))
	out := map[string]any{
		"content":        content,
		"encoding":       encoding,
		"offset":         start,
		"length":         end - start,
		"size":           len(raw),
		"sha256":         hashBytes(raw),
		"truncated":      !complete,
		"complete":       complete,
		"parser_version": "mass-range-v1",
	}
	if text {
		out["total_lines"] = countLines(raw)
	}
	if !complete && end < int64(len(raw)) {
		out["next_offset"] = end
	}
	return out, nil
}
func dataResult(data any, effect string, refs ...storage.Ref) run.ToolResult {
	raw, _ := json.Marshal(data)
	if refs == nil {
		refs = []storage.Ref{}
	}
	return run.ToolResult{Status: "completed", Data: raw, SideEffect: effect, Complete: true, SourceRefs: refs}
}

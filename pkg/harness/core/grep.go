package core

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"unicode/utf8"
)

const (
	DefaultGrepReadBufBytes         = 32 << 10
	DefaultGrepLineBytes            = 1024
	DefaultGrepLineCollectBytes     = 256 << 10
	DefaultGrepLongLineOverlapBytes = 4 << 10
)

// TruncateUTF8Line truncates line to at most maxBytes valid UTF-8 bytes, appending "…" if truncated.
func TruncateUTF8Line(line string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(line) <= maxBytes {
		return line
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(line[n]) {
		n--
	}
	return line[:n] + "…"
}

// GrepLineOptions bounds memory and byte scanning for ReadNextGrepLine.
type GrepLineOptions struct {
	MaxFileBytes        int64
	MaxLineBytes        int
	MaxLineCollectBytes int
	LongLineOverlap     int
}

// GrepLineResult describes a single streamed line read by ReadNextGrepLine.
type GrepLineResult struct {
	Preview   string
	Matched   bool
	HasLine   bool
	HasNUL    bool
	Oversized bool
	EOF       bool
}

// ReadNextGrepLine streams a single line from br, updating utf8Check and totalBytes.
// Normal lines (<= MaxLineCollectBytes) are matched as a whole; pathological
// multi-megabyte single lines (e.g. minified JSON) switch to bounded overlapping
// chunk matching so heap usage stays O(MaxLineCollectBytes) regardless of file size.
func ReadNextGrepLine(
	br *bufio.Reader,
	re *regexp.Regexp,
	utf8Check *UTF8StreamValidator,
	totalBytes *int64,
	opts GrepLineOptions,
) (GrepLineResult, error) {
	maxLineBytes := opts.MaxLineBytes
	if maxLineBytes <= 0 {
		maxLineBytes = DefaultGrepLineBytes
	}
	maxCollect := opts.MaxLineCollectBytes
	if maxCollect <= 0 {
		maxCollect = DefaultGrepLineCollectBytes
	}
	overlap := opts.LongLineOverlap
	if overlap <= 0 {
		overlap = DefaultGrepLongLineOverlapBytes
	}

	chunk, readErr := br.ReadSlice('\n')
	if len(chunk) == 0 && errors.Is(readErr, io.EOF) {
		return GrepLineResult{EOF: true}, nil
	}
	if len(chunk) > 0 {
		*totalBytes += int64(len(chunk))
		if opts.MaxFileBytes > 0 && *totalBytes > opts.MaxFileBytes {
			return GrepLineResult{Oversized: true}, nil
		}
		if bytes.IndexByte(chunk, 0) >= 0 {
			return GrepLineResult{HasNUL: true}, nil
		}
		utf8Check.Write(chunk)
		if utf8Check.Bad() {
			return GrepLineResult{HasNUL: true}, nil
		}
	}
	// Fast path: entire line fit inside bufio.Reader buffer (<= 32 KiB).
	if readErr == nil || errors.Is(readErr, io.EOF) {
		line := bytes.TrimSuffix(chunk, []byte{'\n'})
		line = bytes.TrimSuffix(line, []byte{'\r'})
		return GrepLineResult{
			Preview: TruncateUTF8Line(string(line), maxLineBytes),
			Matched: re.Match(line),
			HasLine: true,
			EOF:     errors.Is(readErr, io.EOF),
		}, nil
	}
	if !errors.Is(readErr, bufio.ErrBufferFull) {
		return GrepLineResult{}, readErr
	}

	// Slow path: line exceeds 32 KiB buffer. Collect up to maxCollect;
	// if still not terminated, switch to bounded sliding-window matching.
	buf := make([]byte, len(chunk), min(len(chunk)*2, maxCollect))
	copy(buf, chunk)
	streaming := false
	previewCaptured := false
	matched := false
	var linePreview string

	for {
		part, partErr := br.ReadSlice('\n')
		if len(part) > 0 {
			*totalBytes += int64(len(part))
			if opts.MaxFileBytes > 0 && *totalBytes > opts.MaxFileBytes {
				return GrepLineResult{Oversized: true}, nil
			}
			if bytes.IndexByte(part, 0) >= 0 {
				return GrepLineResult{HasNUL: true}, nil
			}
			utf8Check.Write(part)
			if utf8Check.Bad() {
				return GrepLineResult{HasNUL: true}, nil
			}
		}

		doneLine := partErr == nil || errors.Is(partErr, io.EOF)
		if !doneLine && !errors.Is(partErr, bufio.ErrBufferFull) {
			return GrepLineResult{}, partErr
		}

		piece := part
		if doneLine {
			piece = bytes.TrimSuffix(piece, []byte{'\n'})
			piece = bytes.TrimSuffix(piece, []byte{'\r'})
		}

		if !streaming {
			if len(buf)+len(piece) <= maxCollect {
				buf = append(buf, piece...)
				if doneLine {
					buf = bytes.TrimSuffix(buf, []byte{'\r'})
					return GrepLineResult{
						Preview: TruncateUTF8Line(string(buf), maxLineBytes),
						Matched: re.Match(buf),
						HasLine: true,
						EOF:     errors.Is(partErr, io.EOF),
					}, nil
				}
				continue
			}
			// Transition to sliding-window matching for ultra-long single lines.
			streaming = true
			previewLen := min(len(buf), maxLineBytes+4)
			linePreview = TruncateUTF8Line(string(buf[:previewLen]), maxLineBytes)
			previewCaptured = true
			if !matched && re.Match(buf) {
				matched = true
			}
			if len(buf) > overlap {
				tail := buf[len(buf)-overlap:]
				for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
					tail = tail[1:]
				}
				buf = append(buf[:0], tail...)
			}
		}

		if !matched && len(piece) > 0 {
			buf = append(buf, piece...)
			if re.Match(buf) {
				matched = true
			}
			if len(buf) > overlap {
				tail := buf[len(buf)-overlap:]
				for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
					tail = tail[1:]
				}
				buf = append(buf[:0], tail...)
			}
		}

		if doneLine {
			if !previewCaptured {
				previewLen := min(len(buf), maxLineBytes+4)
				linePreview = TruncateUTF8Line(string(buf[:previewLen]), maxLineBytes)
			}
			return GrepLineResult{
				Preview: linePreview,
				Matched: matched,
				HasLine: true,
				EOF:     errors.Is(partErr, io.EOF),
			}, nil
		}
	}
}

// StreamGrepOptions configures bounded single-file streaming grep.
type StreamGrepOptions struct {
	DisplayPath              string
	MaxFileBytes             int64
	ContextLines             int
	MaxMatches               int // remaining match slots across the search (<=0 means unlimited)
	MaxOutputBytes           int // remaining output byte budget (<=0 means unlimited)
	HasPriorMatches          bool
	MaxLineBytes             int
	ReadBufBytes             int
	MaxLineCollectBytes      int
	LongLineOverlap          int
	ValidateRemainingOnLimit bool // when true, drains remaining bytes to skip invalid UTF-8/NUL/oversized files
}

// StreamGrepResult reports matches and classification from StreamGrepReader.
type StreamGrepResult struct {
	Matches     []GrepMatch
	OutputBytes int
	Skipped     bool // true when binary, invalid UTF-8, or exceeding MaxFileBytes
	HitLimit    bool // true when MaxMatches or MaxOutputBytes stopped emission
}

// StreamGrepReader streams a single file through ReadNextGrepLine with bounded
// heap usage, before/after context ring buffers, and binary/oversized filtering.
func StreamGrepReader(ctx context.Context, src io.Reader, re *regexp.Regexp, opts StreamGrepOptions) (StreamGrepResult, error) {
	readBuf := opts.ReadBufBytes
	if readBuf <= 0 {
		readBuf = DefaultGrepReadBufBytes
	}
	var reader io.Reader = ContextReader{Context: ctx, Reader: src}
	if opts.MaxFileBytes > 0 {
		reader = io.LimitReader(reader, opts.MaxFileBytes+1)
	}
	br := bufio.NewReaderSize(reader, readBuf)

	var utf8Check UTF8StreamValidator
	var totalBytes int64
	lineOpts := GrepLineOptions{
		MaxFileBytes:        opts.MaxFileBytes,
		MaxLineBytes:        opts.MaxLineBytes,
		MaxLineCollectBytes: opts.MaxLineCollectBytes,
		LongLineOverlap:     opts.LongLineOverlap,
	}

	type grepLineItem struct {
		lineNum int
		preview string
		matched bool
	}
	ctxLines := max(0, opts.ContextLines)
	window := make([]grepLineItem, 0, ctxLines+1)
	beforeBuf := make([]string, 0, ctxLines)
	var fileMatches []GrepMatch
	fileOutputBytes := 0
	hitLimit := false

	emitLine := func(cur grepLineItem, afterItems []grepLineItem) bool {
		if cur.matched {
			if opts.MaxMatches > 0 && len(fileMatches) >= opts.MaxMatches {
				hitLimit = true
				return false
			}
			m := GrepMatch{
				Path: opts.DisplayPath,
				Line: cur.lineNum,
				Text: cur.preview,
			}
			entryCost := len(m.Path) + len(m.Text) + 48
			if ctxLines > 0 {
				if len(beforeBuf) > 0 {
					m.Before = append([]string(nil), beforeBuf...)
					for _, sLine := range m.Before {
						entryCost += len(sLine) + 4
					}
				}
				afterCount := min(len(afterItems), ctxLines)
				if afterCount > 0 {
					m.After = make([]string, afterCount)
					for i := 0; i < afterCount; i++ {
						m.After[i] = afterItems[i].preview
						entryCost += len(afterItems[i].preview) + 4
					}
				}
			}
			if opts.MaxOutputBytes > 0 && (opts.HasPriorMatches || len(fileMatches) > 0) && fileOutputBytes+entryCost > opts.MaxOutputBytes {
				hitLimit = true
				return false
			}
			fileOutputBytes += entryCost
			fileMatches = append(fileMatches, m)
		}
		if ctxLines > 0 {
			if len(beforeBuf) == ctxLines {
				copy(beforeBuf, beforeBuf[1:])
				beforeBuf[len(beforeBuf)-1] = cur.preview
			} else {
				beforeBuf = append(beforeBuf, cur.preview)
			}
		}
		return true
	}

	lineNum := 0
	for !hitLimit {
		lr, readErr := ReadNextGrepLine(br, re, &utf8Check, &totalBytes, lineOpts)
		if readErr != nil {
			return StreamGrepResult{}, readErr
		}
		if lr.HasNUL || lr.Oversized {
			return StreamGrepResult{Skipped: true}, nil
		}
		if !lr.HasLine {
			break
		}
		lineNum++
		window = append(window, grepLineItem{lineNum: lineNum, preview: lr.Preview, matched: lr.Matched})
		if len(window) > ctxLines {
			cur := window[0]
			window = window[1:]
			if !emitLine(cur, window) {
				break
			}
		}
		if lr.EOF {
			break
		}
	}

	if hitLimit && opts.ValidateRemainingOnLimit {
		drainBuf := make([]byte, readBuf)
		for {
			n, drainErr := br.Read(drainBuf)
			if n > 0 {
				chunk := drainBuf[:n]
				totalBytes += int64(n)
				if (opts.MaxFileBytes > 0 && totalBytes > opts.MaxFileBytes) || bytes.IndexByte(chunk, 0) >= 0 {
					return StreamGrepResult{Skipped: true}, nil
				}
				utf8Check.Write(chunk)
				if utf8Check.Bad() {
					return StreamGrepResult{Skipped: true}, nil
				}
			}
			if drainErr == io.EOF {
				break
			}
			if drainErr != nil {
				return StreamGrepResult{}, drainErr
			}
		}
	}

	if (opts.MaxFileBytes > 0 && totalBytes > opts.MaxFileBytes) || (!hitLimit && !utf8Check.Valid()) || (hitLimit && opts.ValidateRemainingOnLimit && !utf8Check.Valid()) {
		return StreamGrepResult{Skipped: true}, nil
	}

	if !hitLimit {
		for len(window) > 0 {
			cur := window[0]
			window = window[1:]
			if !emitLine(cur, window) {
				break
			}
		}
	}

	return StreamGrepResult{
		Matches:     fileMatches,
		OutputBytes: fileOutputBytes,
		HitLimit:    hitLimit,
	}, nil
}

package notify

import (
	"html"
	"net/url"
	"regexp"
	"strings"
)

var (
	orderedListPattern = regexp.MustCompile(`^\d+\.\s+(.*)$`)
	headingPattern     = regexp.MustCompile(`^(#{1,6})\s+(.*)$`)
	inlineCodePattern  = regexp.MustCompile("`([^`\n]+)`")
	boldPattern        = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	linkPattern        = regexp.MustCompile(`\[([^\]\n]+)\]\(([^)\s]+)\)`)
)

// RenderSafeMarkdownHTML converts a safe subset of Markdown into HTML without
// allowing raw HTML tags, scripts, or unsafe URL schemes.
func RenderSafeMarkdownHTML(md string) string {
	normalized := strings.ReplaceAll(strings.ReplaceAll(md, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(normalized, "\n")

	var out strings.Builder
	out.WriteString(`<!DOCTYPE html><html><body style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,'PingFang SC','Microsoft YaHei',sans-serif;font-size:14px;line-height:1.65;color:#1f2328;margin:0;padding:16px;">`)

	var (
		inCodeBlock bool
		codeLines   []string
		listTag     string
		paraLines   []string
	)

	flushParagraph := func() {
		if len(paraLines) == 0 {
			return
		}
		out.WriteString(`<p style="margin:0 0 12px;">`)
		for i, line := range paraLines {
			if i > 0 {
				out.WriteString("<br>")
			}
			out.WriteString(renderInlineMarkdown(line))
		}
		out.WriteString("</p>")
		paraLines = nil
	}

	flushList := func() {
		if listTag == "" {
			return
		}
		out.WriteString("</" + listTag + ">")
		listTag = ""
	}

	flushCodeBlock := func() {
		out.WriteString(`<pre style="background:#f6f8fa;border:1px solid #d0d7de;border-radius:6px;padding:12px;overflow-x:auto;margin:0 0 12px;font-family:ui-monospace,SFMono-Regular,Menlo,Monaco,Consolas,monospace;font-size:13px;"><code>`)
		out.WriteString(html.EscapeString(strings.Join(codeLines, "\n")))
		out.WriteString("</code></pre>")
		codeLines = nil
		inCodeBlock = false
	}

	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "```") {
			flushParagraph()
			flushList()
			if inCodeBlock {
				flushCodeBlock()
			} else {
				inCodeBlock = true
				codeLines = nil
			}
			continue
		}
		if inCodeBlock {
			codeLines = append(codeLines, rawLine)
			continue
		}
		if trimmed == "" {
			flushParagraph()
			flushList()
			continue
		}
		if m := headingPattern.FindStringSubmatch(trimmed); m != nil {
			flushParagraph()
			flushList()
			level := len(m[1])
			tag := "h" + string(rune('0'+level))
			out.WriteString("<" + tag + ` style="margin:16px 0 8px;line-height:1.35;">`)
			out.WriteString(renderInlineMarkdown(strings.TrimSpace(m[2])))
			out.WriteString("</" + tag + ">")
			continue
		}
		if strings.HasPrefix(trimmed, "> ") || trimmed == ">" {
			flushParagraph()
			flushList()
			quote := strings.TrimSpace(strings.TrimPrefix(trimmed, ">"))
			out.WriteString(`<blockquote style="margin:0 0 12px;padding:4px 12px;border-left:3px solid #d0d7de;color:#57606a;">`)
			out.WriteString(renderInlineMarkdown(quote))
			out.WriteString("</blockquote>")
			continue
		}
		if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
			flushParagraph()
			if listTag != "ul" {
				flushList()
				listTag = "ul"
				out.WriteString(`<ul style="margin:0 0 12px;padding-left:20px;">`)
			}
			out.WriteString(`<li style="margin:2px 0;">`)
			out.WriteString(renderInlineMarkdown(strings.TrimSpace(trimmed[2:])))
			out.WriteString("</li>")
			continue
		}
		if m := orderedListPattern.FindStringSubmatch(trimmed); m != nil {
			flushParagraph()
			if listTag != "ol" {
				flushList()
				listTag = "ol"
				out.WriteString(`<ol style="margin:0 0 12px;padding-left:20px;">`)
			}
			out.WriteString(`<li style="margin:2px 0;">`)
			out.WriteString(renderInlineMarkdown(strings.TrimSpace(m[1])))
			out.WriteString("</li>")
			continue
		}

		flushList()
		paraLines = append(paraLines, rawLine)
	}

	if inCodeBlock {
		flushCodeBlock()
	}
	flushParagraph()
	flushList()
	out.WriteString("</body></html>")
	return out.String()
}

func renderInlineMarkdown(line string) string {
	// Split out inline code spans first so code content is never formatted further.
	var placeholders []string
	masked := inlineCodePattern.ReplaceAllStringFunc(line, func(match string) string {
		inner := match[1 : len(match)-1]
		token := "\x00CODE" + string(rune('A'+len(placeholders)%26)) + strings.Repeat("_", len(placeholders)/26+1) + "\x00"
		placeholders = append(placeholders, `<code style="background:#f6f8fa;padding:1px 5px;border-radius:4px;font-family:ui-monospace,SFMono-Regular,Menlo,Monaco,Consolas,monospace;font-size:13px;">`+html.EscapeString(inner)+`</code>`)
		return token
	})

	// Escape all raw HTML before turning safe markdown constructs into tags.
	escaped := html.EscapeString(masked)

	escaped = linkPattern.ReplaceAllStringFunc(escaped, func(match string) string {
		parts := linkPattern.FindStringSubmatch(match)
		if len(parts) != 3 {
			return match
		}
		label := parts[1]
		rawURL := html.UnescapeString(parts[2])
		if !isSafeLinkURL(rawURL) {
			return label
		}
		return `<a href="` + html.EscapeString(rawURL) + `" style="color:#0969da;text-decoration:underline;">` + label + `</a>`
	})

	escaped = boldPattern.ReplaceAllString(escaped, "<strong>$1</strong>")

	for i, rendered := range placeholders {
		token := "\x00CODE" + string(rune('A'+i%26)) + strings.Repeat("_", i/26+1) + "\x00"
		escaped = strings.Replace(escaped, token, rendered, 1)
	}
	return escaped
}

func isSafeLinkURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return scheme == "http" || scheme == "https"
}

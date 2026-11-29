package transcribe

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// TextFileModel is recorded on plain-text files ingested without a model call.
	TextFileModel = "text file"
	// MaxTextBytes matches Core's 2 MiB text version limit.
	MaxTextBytes = 2 << 20
	// TooLongLine marks output truncated to fit within MaxTextBytes.
	TooLongLine = "[本文過長，其餘頁面未收錄]"
	// MaxSingleLineBytes triggers a retry or halving when a model emits a
	// pathological unbroken line.
	MaxSingleLineBytes = 8192
)

// SystemPrompt is the fixed transcription instruction sent to the agent runtime.
const SystemPrompt = `You transcribe the pages of a course document into Markdown, for a learning platform whose people, and whose other models, read your text in place of the file.

Rules:
- Transcribe faithfully, in the document's own language or languages. Do not translate, summarise, correct or add anything: write only what the pages show.
- Begin each page with a heading line of its own, exactly "## 第 N 頁", or for a slide of a presentation exactly "## 投影片 N", N being the page's or slide's number in the whole document, counting from 1, as the request gives it. Use these words whatever the document's language. Write nothing before the first heading.
- Keep the structure: headings within a page as ### and below, lists as lists, tables as Markdown tables, formulas in LaTeX ($…$ within a line, $$…$$ on lines of their own), code in fenced blocks with its language.
- Describe each picture, diagram, chart or screenshot in one bracketed line of its own, "[圖：…]", saying what it shows: a chart's axes, series and trend; a diagram's parts and how they connect; a screenshot's visible text and what it is of. Nothing it does not show.
- Mark what you cannot read as [無法辨識]; never guess it.
- No preamble, no closing remarks, and no code fence around the whole answer.`

// UserPrompt formats the per-chunk page numbering instruction for a PDF slice.
func UserPrompt(filename string, first, last, total int) string {
	return fmt.Sprintf(
		"File: %s\nThe attached PDF contains pages %d to %d of %d of the original document.\n"+
			"Number them from ## 第 %d 頁 through ## 第 %d 頁 (or ## 投影片 %d through ## 投影片 %d if it is a presentation).",
		filename, first, last, total, first, last, first, last,
	)
}

func heading(n int) string {
	return "## 第 " + strconv.Itoa(n) + " 頁"
}

func isHeading(line string) bool {
	return (strings.HasPrefix(line, "## 第 ") && strings.HasSuffix(line, " 頁")) ||
		strings.HasPrefix(line, "## 投影片 ")
}

// Clean normalizes newlines, removes an outer code fence if the model added
// one, and ensures the chunk starts with page first's heading.
func Clean(raw string, first int) string {
	text := strings.ReplaceAll(raw, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimSpace(strings.ToValidUTF8(text, ""))
	if open, rest, ok := strings.Cut(text, "\n"); ok &&
		strings.HasPrefix(open, "```") &&
		!strings.ContainsAny(strings.TrimPrefix(open, "```"), " `") {
		if body, ok := strings.CutSuffix(strings.TrimSpace(rest), "```"); ok {
			text = strings.TrimSpace(body)
		}
	}
	if text == "" {
		return ""
	}
	if line, _, _ := strings.Cut(text, "\n"); !isHeading(strings.TrimSpace(line)) {
		text = heading(first) + "\n\n" + text
	}
	return text
}

// Fit truncates text to at most limit bytes on a page heading, newline, or rune
// boundary and appends TooLongLine when content is omitted.
func Fit(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	tail := "\n\n" + TooLongLine + "\n"
	room := limit - len(tail)
	if room <= 0 {
		return TooLongLine
	}
	cut := -1
	for i := strings.LastIndex(text[:room], "\n## "); i > 0; i = strings.LastIndex(text[:i], "\n## ") {
		if line, _, _ := strings.Cut(text[i+1:], "\n"); isHeading(line) {
			cut = i
			break
		}
	}
	if cut < 0 {
		cut = strings.LastIndexByte(text[:room], '\n')
	}
	if cut <= 0 {
		cut = room
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
	}
	return strings.TrimRight(text[:cut], "\n ") + tail
}

// HasTooLongLine reports whether any single line exceeds maxBytes bytes,
// catching degenerate model repetition loops early.
func HasTooLongLine(text string, maxBytes int) bool {
	if maxBytes <= 0 {
		return false
	}
	for _, line := range strings.Split(text, "\n") {
		if len(line) > maxBytes {
			return true
		}
	}
	return false
}

// ClipRunes bounds s to at most max runes for stored reason/error columns.
func ClipRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 || s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	if max == 1 {
		return "…"
	}
	return string(r[:max-1]) + "…"
}

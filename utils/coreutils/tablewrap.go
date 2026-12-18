package coreutils

import (
	"strings"

	"github.com/jedib0t/go-pretty/v6/text"
)

// wrapAtWordBoundaries wraps s to lines of at most width display columns. It breaks after a space or a "/",
// and never inside a word. A single word that is wider than width is cut as a last resort.
// Width is the display width: a wide character (for example CJK) counts as two columns, and an ANSI
// escape sequence counts as zero. A colour that is open at the end of a line is closed there and
// opened again on the next line. A tab becomes four spaces, as in go-pretty. It does not wrap when width
// is zero or negative.
func wrapAtWordBoundaries(s string, width int) string {
	if width <= 0 {
		return s
	}
	s = strings.ReplaceAll(s, "\t", "    ")
	var lines []string
	for _, paragraph := range strings.Split(s, "\n") {
		lines = append(lines, wrapParagraph(paragraph, width)...)
	}
	return strings.Join(restoreEscapeSequences(lines), "\n")
}

// restoreEscapeSequences closes an open ANSI sequence at the end of a line and opens it again at the
// start of the next line, so that each line of a wrapped cell keeps its own formatting.
func restoreEscapeSequences(lines []string) []string {
	var parser text.EscSeqParser
	for index, line := range lines {
		openSequence := parser.Sequence()
		parser.ParseString(line)
		if openSequence != "" {
			line = openSequence + line
		}
		if parser.Sequence() != "" {
			line += text.EscapeReset
		}
		lines[index] = line
	}
	return lines
}

func wrapParagraph(paragraph string, width int) []string {
	var lines []string
	line := ""
	flush := func() {
		if trimmed := strings.TrimRight(line, " "); trimmed != "" {
			lines = append(lines, trimmed)
		}
		line = ""
	}
	for _, token := range splitWrapTokens(paragraph) {
		if text.StringWidthWithoutEscSequences(strings.TrimRight(token, " ")) > width {
			// A word that cannot fit on any line: cut it. WrapHard keeps escape sequences intact.
			flush()
			// WrapHard drops trailing spaces, so keep them for the join with the next word.
			trailingSpaces := token[len(strings.TrimRight(token, " ")):]
			cutLines := strings.Split(text.WrapHard(token, width), "\n")
			lines = append(lines, cutLines[:len(cutLines)-1]...)
			token = cutLines[len(cutLines)-1] + trailingSpaces
		}
		if text.StringWidthWithoutEscSequences(strings.TrimRight(line+token, " ")) > width {
			flush()
		}
		line += token
	}
	flush()
	if len(lines) == 0 {
		return []string{""}
	}
	return lines
}

// splitWrapTokens splits s after each space and after each "/", so that a token is a word that can stay whole.
func splitWrapTokens(s string) []string {
	var tokens []string
	start := 0
	for i, char := range s {
		if char == ' ' || char == '/' {
			tokens = append(tokens, s[start:i+1])
			start = i + 1
		}
	}
	if start < len(s) {
		tokens = append(tokens, s[start:])
	}
	return tokens
}

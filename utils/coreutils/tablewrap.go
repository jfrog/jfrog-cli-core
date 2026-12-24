package coreutils

import (
	"regexp"
	"strings"

	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/rivo/uniseg"
)

// trailingEscapes matches the ANSI escape sequences at the end of a string.
var trailingEscapes = regexp.MustCompile(`(?:\x1b\[[0-9;]*[A-Za-z])+$`)

// trimTrailingSpaces removes the spaces at the end of s. Spaces that stand before a trailing escape
// sequence (a colour reset) are removed too, and the sequence is kept.
func trimTrailingSpaces(s string) string {
	escapes := trailingEscapes.FindString(s)
	return strings.TrimRight(s[:len(s)-len(escapes)], " ") + escapes
}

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
		if trimmed := trimTrailingSpaces(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
		line = ""
	}
	for _, token := range splitWrapTokens(paragraph) {
		word := strings.TrimRight(token, " ")
		if text.StringWidthWithoutEscSequences(word) > width {
			// A word that cannot fit on any line: cut it. Escape sequences stay whole and count as zero width.
			flush()
			trailingSpaces := token[len(word):]
			cutLines := cutWord(word, width)
			lines = append(lines, cutLines[:len(cutLines)-1]...)
			token = cutLines[len(cutLines)-1] + trailingSpaces
		}
		if text.StringWidthWithoutEscSequences(trimTrailingSpaces(line+token)) > width {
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

// cutWord cuts word into pieces of at most width display columns. It adds the display width of each
// grapheme cluster, so a wide character (width 2) or a joined emoji moves to the next piece when it does not fit.
// A piece holds at least one cluster, so a wide character is never lost when width is 1. ANSI escape sequences stay whole.
func cutWord(word string, width int) []string {
	var pieces []string
	var piece strings.Builder
	pieceWidth := 0
	for index := 0; index < len(word); {
		if word[index] == 0x1b && index+1 < len(word) && word[index+1] == '[' {
			end := index + 2
			for end < len(word) && (word[end] < 0x40 || word[end] > 0x7e) {
				end++
			}
			if end < len(word) {
				end++
			}
			piece.WriteString(word[index:end])
			index = end
			continue
		}
		// A grapheme cluster is one glyph on screen (for example a joined emoji). Never cut inside it.
		cluster, _, _, _ := uniseg.FirstGraphemeClusterInString(word[index:], -1)
		clusterWidth := text.StringWidthWithoutEscSequences(cluster)
		if pieceWidth > 0 && pieceWidth+clusterWidth > width {
			pieces = append(pieces, piece.String())
			piece.Reset()
			pieceWidth = 0
		}
		piece.WriteString(cluster)
		pieceWidth += clusterWidth
		index += len(cluster)
	}
	return append(pieces, piece.String())
}

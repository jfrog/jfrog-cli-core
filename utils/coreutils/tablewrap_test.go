package coreutils

import (
	"strings"
	"testing"

	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWrapAtWordBoundaries(t *testing.T) {
	tests := []struct {
		name  string
		input string
		width int
		want  string
	}{
		{name: "keeps words whole", input: "Executed successfully with no issues.", width: 14, want: "Executed\nsuccessfully\nwith no\nissues."},
		{name: "breaks a path after a slash", input: "/Users/someone/project/.claude/skills/find-skills", width: 24, want: "/Users/someone/project/\n.claude/skills/\nfind-skills"},
		{name: "cuts a long word as last resort", input: "abcdefghijklmnop", width: 6, want: "abcdef\nghijkl\nmnop"},
		{name: "word equal to the width stays on one line", input: "abcdef ghijkl", width: 6, want: "abcdef\nghijkl"},
		{name: "short text is unchanged", input: "short", width: 20, want: "short"},
		{name: "empty text", input: "", width: 20, want: ""},
		{name: "zero width does not wrap", input: "text", width: 0, want: "text"},
		{name: "negative width does not wrap", input: "text", width: -3, want: "text"},
		{name: "width one cuts every character", input: "abc", width: 1, want: "a\nb\nc"},
		{name: "keeps an existing newline", input: "one two\nthree four", width: 7, want: "one two\nthree\nfour"},
		{name: "only spaces gives one empty line", input: "     ", width: 3, want: ""},
		{name: "keeps the space after a cut word", input: "abcdefghij kl", width: 7, want: "abcdefg\nhij kl"},
		{name: "expands a tab to four spaces", input: "a\tb", width: 10, want: "a    b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, wrapAtWordBoundaries(tt.input, tt.width))
		})
	}
}

func TestWrapAtWordBoundariesCountsDisplayWidth(t *testing.T) {
	// Each CJK character is two columns wide, so four characters do not fit in width 6.
	got := wrapAtWordBoundaries("日本語の 説明です", 6)
	for _, line := range strings.Split(got, "\n") {
		assert.LessOrEqual(t, text.StringWidthWithoutEscSequences(line), 6, "line %q", line)
	}
	assert.Equal(t, "日本語\nの\n説明で\nす", got)
}

// A wide character that crosses the limit moves to the next line, so no line is wider than the column.
func TestWrapAtWordBoundariesCutsWideCharactersWithinWidth(t *testing.T) {
	assert.Equal(t, "日本\nbdd\n本", wrapAtWordBoundaries("日本bdd本", 4))
	for _, width := range []int{1, 2, 3, 4, 5, 7} {
		got := wrapAtWordBoundaries("日本bdd本x日本語abc", width)
		for _, line := range strings.Split(got, "\n") {
			// A wide character is two columns, so width 1 cannot be met. All other widths must hold.
			if width > 1 {
				assert.LessOrEqual(t, text.StringWidthWithoutEscSequences(line), width, "width %d, line %q", width, line)
			}
		}
		assert.Equal(t, "日本bdd本x日本語abc", strings.ReplaceAll(got, "\n", ""), "no character is lost at width %d", width)
	}
}

// A joined emoji (woman + ZWJ + laptop) is one glyph. It moves to the next line as a whole, never split.
func TestWrapAtWordBoundariesKeepsJoinedEmojiWhole(t *testing.T) {
	const emoji = "\U0001F469\u200D\U0001F4BB"
	got := wrapAtWordBoundaries(emoji+"abcd", 3)
	assert.Equal(t, emoji+"\nabc\nd", got)
	assert.Equal(t, emoji, wrapAtWordBoundaries(emoji, 1), "a cluster wider than the column is kept")
}

// A colour reset after a trailing space does not make an empty line. The text wraps like the uncoloured text.
func TestWrapAtWordBoundariesTrailingResetKeepsOneLine(t *testing.T) {
	assert.Equal(t, "red", wrapAtWordBoundaries("red ", 3))
	assert.Equal(t, "\x1b[31mred\x1b[0m", wrapAtWordBoundaries("\x1b[31mred \x1b[0m", 3))
}

func TestWrapAtWordBoundariesIgnoresEscapeSequences(t *testing.T) {
	colored := "\x1b[31mred\x1b[0m text here"
	got := wrapAtWordBoundaries(colored, 9)
	assert.Equal(t, "\x1b[31mred\x1b[0m text\nhere", got, "the escape sequence is not counted and is not split")
}

func TestWrapAtWordBoundariesRestoresColorOnEveryLine(t *testing.T) {
	colored := "\x1b[31mred text here\x1b[0m"
	got := wrapAtWordBoundaries(colored, 5)
	assert.Equal(t, "\x1b[31mred\x1b[0m\n\x1b[31mtext\x1b[0m\n\x1b[31mhere\x1b[0m", got)
	for _, line := range strings.Split(got, "\n") {
		assert.LessOrEqual(t, text.StringWidthWithoutEscSequences(line), 5)
	}
}

type wrapTestRow struct {
	Name   string `col-name:"Name"`
	Detail string `col-name:"Detail"`
}

func setMaxColWidth(t *testing.T, width int) {
	t.Helper()
	previous := DefaultMaxColWidth
	DefaultMaxColWidth = width
	t.Cleanup(func() { DefaultMaxColWidth = previous })
}

// PrepareTable keeps its output: it still breaks a cell at the maximum column width.
func TestPrepareTableKeepsHardWrap(t *testing.T) {
	setMaxColWidth(t, 14)
	rows := []wrapTestRow{{Name: "a", Detail: "Executed successfully with no issues."}}
	writer, err := PrepareTable(rows, "", false)
	require.NoError(t, err)
	assert.Contains(t, writer.Render(), "Executed succe")
}

// The word-wrap option breaks at word boundaries in every column.
func TestPrepareTableWrapWords(t *testing.T) {
	setMaxColWidth(t, 14)
	rows := []wrapTestRow{{Name: "find-skills/long/name/here", Detail: "Executed successfully with no issues."}}
	writer, err := prepareTable(rows, "", false, true)
	require.NoError(t, err)
	out := writer.Render()
	assert.Contains(t, out, "successfully")
	assert.Contains(t, out, "find-skills/")
	for _, line := range strings.Split(out, "\n") {
		assert.NotContains(t, line, "succe ", "a word must not be cut in the middle: %q", line)
	}
}

// A table without long cells prints the same with and without the option.
func TestPrepareTableWrapWordsKeepsShortTable(t *testing.T) {
	setMaxColWidth(t, 14)
	short := []wrapTestRow{{Name: "a", Detail: "ok"}}
	plain, err := PrepareTable(short, "", false)
	require.NoError(t, err)
	wrapped, err := prepareTable(short, "", false, true)
	require.NoError(t, err)
	assert.Equal(t, plain.Render(), wrapped.Render())
}

func TestPrintTableWrapWords(t *testing.T) {
	var rows []wrapTestRow
	assert.NoError(t, PrintTableWrapWords(rows, "", "nothing to show", false), "an empty table prints the message")
	rows = []wrapTestRow{{Name: "a", Detail: "a short cell"}}
	assert.NoError(t, PrintTableWrapWords(rows, "Title", "nothing to show", false))
}

type wrapSubRow struct {
	Left  string `col-name:"Left"`
	Right string `col-name:"Right"`
}

type wrapEmbeddedRow struct {
	Name string       `col-name:"Name"`
	Subs []wrapSubRow `embed-table:"true"`
}

// A wrapped cell in an embedded table needs the same number of padding lines as the rendering uses, so that
// the next sub-row stays on the same line in every column.
func TestPrepareTableWrapWordsKeepsEmbeddedRowsAligned(t *testing.T) {
	setMaxColWidth(t, 6)
	rows := []wrapEmbeddedRow{{Name: "n", Subs: []wrapSubRow{
		{Left: "aaaa bbbb", Right: "x"},
		{Left: "c", Right: "y"},
	}}}
	writer, err := prepareTable(rows, "", false, true)
	require.NoError(t, err)
	var lineWithC string
	for _, line := range strings.Split(writer.Render(), "\n") {
		if strings.Contains(line, "c") && !strings.Contains(line, "Left") {
			lineWithC = line
		}
	}
	assert.Contains(t, lineWithC, "y", "the second sub-row must keep its columns on one line")
}

func TestCountLinesInCellWrapsAtWords(t *testing.T) {
	content := "Executed successfully with no issues."
	// Hard wrap estimates by length: 37 characters in width 14 need 3 lines.
	assert.Equal(t, 3, countLinesInCell(content, 14, false))
	// Word wrap needs 4 lines: "Executed", "successfully", "with no", "issues."
	assert.Equal(t, 4, countLinesInCell(content, 14, true))
	assert.Equal(t, 1, countLinesInCell(content, 0, true))
}

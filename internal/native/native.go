// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

// Package native reads formats that carry their own structure, with no
// model: the page's blocks come from the file itself. A native page's
// blocks have no box, because the format says what a block is and not where
// it sits on a page.
package native

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"latere.ai/x/lectio/document"
	"latere.ai/x/lectio/internal/fault"
)

// The media types this package reads.
const (
	TypeText     = "text/plain"
	TypeMarkdown = "text/markdown"
	TypeCSV      = "text/csv"
	TypeDOCX     = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	TypeXLSX     = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	TypeXLSM     = "application/vnd.ms-excel.sheet.macroenabled.12"
)

// Reads reports whether this package reads a media type.
func Reads(mediaType string) bool {
	switch mediaType {
	case TypeText, TypeMarkdown, TypeCSV, TypeDOCX, TypeXLSX, TypeXLSM:
		return true
	}
	return false
}

// Pages reads a file into pages. Text, Markdown and a word-processing
// document are one page of blocks; a delimited table is one page holding
// one table; a workbook is one page per sheet. maxPages is the most pages a
// document may have, zero for no limit: a workbook that lists more sheets
// is refused before any sheet is read.
func Pages(ctx context.Context, data []byte, mediaType string, maxPages int) ([]document.Page, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch mediaType {
	case TypeDOCX:
		return readDOCX(ctx, data, limits)
	case TypeXLSX, TypeXLSM:
		// A workbook with macros is read as one without: its cells are
		// the same parts, and the macros are a part nothing here opens.
		return readXLSX(ctx, data, maxPages, limits)
	}
	if !utf8.Valid(data) {
		return nil, fault.New(fault.DocumentCorrupt, "the file is not UTF-8 text")
	}
	var blocks []document.Block
	var err error
	switch mediaType {
	case TypeText:
		blocks, err = paragraphs(string(data), limits)
	case TypeMarkdown:
		blocks, err = markdown(string(data), limits)
	case TypeCSV:
		blocks, err = delimited(data, limits)
	default:
		err = fault.New(fault.UnsupportedMediaType, "%s is not read natively", mediaType)
	}
	if err != nil {
		return nil, err
	}
	return []document.Page{{
		Number: 1, State: document.PageSucceeded, Source: document.SourceNative,
		Blocks: document.Number(1, blocks),
		Usage:  &document.Usage{Pages: 1},
	}}, nil
}

// paragraphs splits plain text at blank lines. Each run of lines is a block
// of text.
func paragraphs(s string, b bounds) ([]document.Block, error) {
	var out []document.Block
	for part := range strings.SplitSeq(strings.ReplaceAll(s, "\r\n", "\n"), "\n\n") {
		if text := strings.TrimSpace(part); text != "" {
			if out = append(out, document.Block{Kind: document.KindText, Text: text}); len(out) > b.blocks {
				return nil, tooManyBlocks(b)
			}
		}
	}
	return out, nil
}

// markdown reads the block structure Markdown states outright: headings by
// their marks, list items, fenced code, and paragraphs. It is not a full
// Markdown parser; what it does not recognize is text, which loses no
// content.
func markdown(s string, b bounds) ([]document.Block, error) {
	var out []document.Block
	// The lines of the open paragraph and of the open fence, each ended by
	// a newline. They are kept as text, since a list of short lines costs
	// many times their bytes.
	var para, code strings.Builder
	inCode := false

	flush := func() {
		if text := strings.TrimSpace(para.String()); text != "" {
			out = append(out, document.Block{Kind: document.KindText, Text: text})
		}
		para.Reset()
	}
	fence := func() {
		out = append(out, document.Block{Kind: document.KindCode, Text: strings.TrimSuffix(code.String(), "\n")})
		code.Reset()
	}

	lines := bufio.NewScanner(strings.NewReader(s))
	lines.Buffer(make([]byte, 0, 64<<10), len(s)+1)
	for lines.Scan() {
		if len(out) > b.blocks {
			return nil, tooManyBlocks(b)
		}
		line := strings.TrimRight(lines.Text(), "\r")
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "```"):
			if inCode {
				fence()
			} else {
				flush()
			}
			inCode = !inCode
		case inCode:
			code.WriteString(line)
			code.WriteByte('\n')
		case trimmed == "":
			flush()
		case headingLevel(trimmed) > 0:
			flush()
			level := headingLevel(trimmed)
			kind := document.KindHeading
			if level == 1 {
				kind = document.KindTitle
			}
			out = append(out, document.Block{Kind: kind, Level: level, Text: strings.TrimSpace(strings.TrimRight(trimmed[level:], "#"))})
		case listItem(trimmed) != "":
			flush()
			out = append(out, document.Block{Kind: document.KindListItem, Text: listItem(trimmed)})
		default:
			para.WriteString(trimmed)
			para.WriteByte('\n')
		}
	}
	if inCode {
		// A fence that never closes still holds its lines.
		fence()
	}
	if flush(); len(out) > b.blocks {
		return nil, tooManyBlocks(b)
	}
	return out, nil
}

// headingLevel returns 1 to 6 for a line that opens with that many number
// signs and a space, and 0 otherwise.
func headingLevel(line string) int {
	n := 0
	for n < len(line) && line[n] == '#' {
		n++
	}
	if n == 0 || n > 6 || n == len(line) || line[n] != ' ' {
		return 0
	}
	return n
}

// listItem returns the text of a list item, or the empty string for a line
// that is not one. A list item opens with a dash, an asterisk or a plus and
// a space, or with a number, a period and a space.
func listItem(line string) string {
	for _, mark := range []string{"- ", "* ", "+ "} {
		if rest, ok := strings.CutPrefix(line, mark); ok {
			return strings.TrimSpace(rest)
		}
	}
	number, rest, ok := strings.Cut(line, ". ")
	if !ok {
		return ""
	}
	if _, err := strconv.Atoi(number); err != nil {
		return ""
	}
	return strings.TrimSpace(rest)
}

// errCommas is what a commas returns past its bound.
var errCommas = errors.New("a record is over its bound")

// commas is a table's bytes on their way to the CSV reader. It fails once
// more than max commas passed since n was last cleared. The reader returns
// a record whole, at many bytes a field, so a record is held to the commas
// it can be split at.
type commas struct {
	r      io.Reader
	max, n int64
}

func (c *commas) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if c.n += int64(bytes.Count(p[:n], []byte(","))); c.n > c.max {
		return 0, errCommas
	}
	return n, err
}

// delimited reads a delimited table into one table block. The table is
// counted as its rows times its longest one, which is what a view that
// writes every position of it costs.
func delimited(data []byte, b bounds) ([]document.Block, error) {
	src := &commas{r: bytes.NewReader(data), max: b.cells}
	r := csv.NewReader(src)
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	var cells []document.Cell
	rows, cols := 0, 0
	for {
		record, err := r.Read()
		switch {
		case errors.Is(err, io.EOF):
			if rows == 0 {
				return nil, nil
			}
			return []document.Block{tableOf(rows, cols, cells)}, nil
		case errors.Is(err, errCommas):
			return nil, tooManyCells(b)
		case err != nil:
			return nil, fault.Wrap(fault.DocumentCorrupt, err, "the table could not be read")
		}
		src.n = 0
		cols = max(cols, len(record))
		if int64(rows+1)*int64(cols) > b.cells {
			return nil, tooManyCells(b)
		}
		for col, value := range record {
			cells = append(cells, document.Cell{Row: rows, Col: col, Text: value})
		}
		rows++
	}
}

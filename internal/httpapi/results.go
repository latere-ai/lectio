// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"slices"
	"strconv"

	"latere.ai/x/pkg/httpjson"

	"latere.ai/x/lectio/document"
	"latere.ai/x/lectio/internal/assemble"
	"latere.ai/x/lectio/internal/fault"
	"latere.ai/x/lectio/internal/intake/pages"
	"latere.ai/x/lectio/internal/store"
)

// The bounds of a chunk's size, in characters.
const (
	minChunk     = 200
	maxChunk     = 100000
	defaultChunk = 6000
)

// oneOf reads a query parameter that takes one of a few values. The first
// is the default.
func oneOf(r *http.Request, name string, values ...string) (string, error) {
	got := r.URL.Query().Get(name)
	if got == "" {
		return values[0], nil
	}
	if !slices.Contains(values, got) {
		return "", invalid(name, "%s is one of %v", name, values)
	}
	return got, nil
}

// pageSelection reads which pages of a parse the pages parameter names. Nil is
// every page. A parse that ended before its pages were counted has none to
// select from.
func pageSelection(r *http.Request, p store.Parse) ([]int, error) {
	selection := r.URL.Query().Get("pages")
	if selection == "" {
		return nil, nil
	}
	total := 0
	switch {
	case p.Manifest != nil:
		total = p.Manifest.PagesTotal
	case !p.Terminal():
		return nil, fault.New(fault.DocumentNotReady, "parse %s has not counted its pages yet", p.ID)
	}
	return pages.Select(selection, total)
}

// assembled returns a parse, its document, and its pages, once the parse
// has assembled them.
func (s *Server) assembled(r *http.Request, c call) (store.Parse, document.Document, []document.Page, error) {
	p, _, err := s.parse(r, c)
	if err != nil {
		return p, document.Document{}, nil, err
	}
	doc, ok, err := s.Backend.Document(r.Context(), p)
	if err != nil {
		return p, doc, nil, err
	}
	if !ok {
		return p, doc, nil, fault.New(fault.DocumentNotReady, "parse %s is %s and has not assembled its pages", p.ID, p.State)
	}
	read, err := s.Backend.Pages(r.Context(), p)
	return p, doc, read, err
}

// getDocument serves the document: its index as JSON, or its content as
// Markdown or text. The rendering is made now, from the stored blocks, by
// the view the caller asked for.
func (s *Server) getDocument(w http.ResponseWriter, r *http.Request, c call) error {
	format, err := oneOf(r, "format", "json", "markdown", "text")
	if err != nil {
		return err
	}
	view := assemble.View{}
	if view.Tables, err = oneOf(r, "tables", assemble.TablesAuto, assemble.TablesMarkdown, assemble.TablesHTML); err != nil {
		return err
	}
	if view.Repeated, err = oneOf(r, "repeated", assemble.RepeatedOnce, assemble.RepeatedKeep, assemble.RepeatedDrop); err != nil {
		return err
	}
	if raw := r.URL.Query().Get("page_breaks"); raw != "" {
		if view.PageBreaks, err = strconv.ParseBool(raw); err != nil {
			return invalid("page_breaks", "page_breaks is true or false")
		}
	}

	p, doc, read, err := s.assembled(r, c)
	if err != nil {
		return err
	}
	if format == "json" {
		httpjson.Write(w, http.StatusOK, doc)
		return nil
	}
	if view.Pages, err = pageSelection(r, p); err != nil {
		return err
	}

	// The rendering is built before the first byte is sent, so a failure
	// is still an error response and not half a document.
	var out bytes.Buffer
	contentType := "text/plain; charset=utf-8"
	if format == "markdown" {
		contentType = "text/markdown; charset=utf-8"
		err = assemble.Markdown(&out, read, doc.Outline, view)
	} else {
		err = assemble.Text(&out, read, view)
	}
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", contentType)
	_, _ = w.Write(out.Bytes())
	return nil
}

// listPages lists the pages the parse reads, each with its state. A page
// that was not read yet is pending.
func (s *Server) listPages(w http.ResponseWriter, r *http.Request, c call) error {
	p, _, err := s.parse(r, c)
	if err != nil {
		return err
	}
	summaries, err := s.Backend.Summaries(r.Context(), p)
	if err != nil {
		return err
	}
	read := map[int]document.PageSummary{}
	for _, summary := range summaries {
		read[summary.Number] = summary
	}
	out := struct {
		Pages []document.PageSummary `json:"pages"`
	}{Pages: []document.PageSummary{}}
	if p.Manifest != nil {
		for _, n := range p.Manifest.Selected {
			summary, ok := read[n]
			if !ok {
				summary = document.PageSummary{Number: n, State: document.PagePending}
			}
			out.Pages = append(out.Pages, summary)
		}
	}
	httpjson.Write(w, http.StatusOK, out)
	return nil
}

// page returns one page of the parse the request names, and the parse,
// once the caller may read it. A page the parse does not read is not
// found; one it has not read yet is not ready.
func (s *Server) page(r *http.Request, c call, n int) (store.Parse, document.Page, error) {
	ctx := r.Context()
	p, _, err := s.parse(r, c)
	if err != nil {
		return p, document.Page{}, err
	}
	if p.Manifest != nil && !slices.Contains(p.Manifest.Selected, n) {
		return p, document.Page{}, fault.New(fault.PageNotFound, "parse %s reads no page %d", p.ID, n)
	}
	page, ok, err := s.Backend.Page(ctx, p, n)
	if err != nil {
		return p, document.Page{}, err
	}
	if !ok {
		if p.Terminal() {
			// The parse ended before it knew its pages, so there is none.
			return p, document.Page{}, fault.New(fault.PageNotFound, "parse %s ended with no page %d", p.ID, n)
		}
		return p, document.Page{}, fault.New(fault.PageNotReady, "page %d of parse %s has not been read yet", n, p.ID)
	}
	return p, page, nil
}

func pageNumber(r *http.Request) (int, error) {
	n, err := strconv.Atoi(r.PathValue("page"))
	if err != nil || n < 1 {
		return 0, invalid("page", "a page is a number from 1")
	}
	return n, nil
}

func (s *Server) getPage(w http.ResponseWriter, r *http.Request, c call) error {
	n, err := pageNumber(r)
	if err != nil {
		return err
	}
	_, page, err := s.page(r, c, n)
	if err != nil {
		return err
	}
	httpjson.Write(w, http.StatusOK, page)
	return nil
}

func (s *Server) getPageImage(w http.ResponseWriter, r *http.Request, c call) error {
	n, err := pageNumber(r)
	if err != nil {
		return err
	}
	p, _, err := s.page(r, c, n)
	if err != nil {
		return err
	}
	img, ok, err := s.Backend.Image(r.Context(), p, n)
	if err != nil {
		return err
	}
	if !ok {
		return fault.New(fault.PageNotFound, "page %d was not read from an image, so it has none", n)
	}
	w.Header().Set("Content-Type", img.MediaType)
	_, _ = w.Write(img.Data)
	return nil
}

func (s *Server) getBlock(w http.ResponseWriter, r *http.Request, c call) error {
	ref := r.PathValue("ref")
	n, _, err := document.ParseRef(ref)
	if err != nil {
		return invalid("ref", "a block's ref is <page>.<order>")
	}
	_, page, err := s.page(r, c, n)
	if err != nil {
		return err
	}
	block, err := page.Find(ref)
	if err != nil {
		return fault.New(fault.BlockNotFound, "page %d holds no block %s", n, ref)
	}
	httpjson.Write(w, http.StatusOK, block)
	return nil
}

// listBlocks serves the blocks of every page read so far, one JSON object
// per line, in page and reading order. It is the bulk read: a caller that
// wants all of a long document asks once and not once per page. It answers
// while the parse runs, with what has been read.
func (s *Server) listBlocks(w http.ResponseWriter, r *http.Request, c call) error {
	p, _, err := s.parse(r, c)
	if err != nil {
		return err
	}
	only, err := pageSelection(r, p)
	if err != nil {
		return err
	}

	read, err := s.Backend.Pages(r.Context(), p)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	enc := jsontext.NewEncoder(&out, bodyText)
	for _, page := range read {
		if only != nil && !slices.Contains(only, page.Number) {
			continue
		}
		for _, block := range page.Blocks {
			if err := json.MarshalEncode(enc, block, bodyText); err != nil {
				return err
			}
		}
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	_, _ = w.Write(out.Bytes())
	return nil
}

// listChunks serves the document cut into chunks, one JSON object per
// line. The cut is made now, so another strategy or size is another read.
func (s *Server) listChunks(w http.ResponseWriter, r *http.Request, c call) error {
	by, err := oneOf(r, "by", assemble.BySection, assemble.ByPage)
	if err != nil {
		return err
	}
	size := defaultChunk
	if raw := r.URL.Query().Get("max_chars"); raw != "" {
		if size, err = strconv.Atoi(raw); err != nil || size < minChunk || size > maxChunk {
			return invalid("max_chars", "max_chars is from %d to %d", minChunk, maxChunk)
		}
	}
	_, _, read, err := s.assembled(r, c)
	if err != nil {
		return err
	}

	// Encoded before the first byte is sent, as a document is, so a
	// failure is an error response and not half a list.
	var out bytes.Buffer
	enc := jsontext.NewEncoder(&out, bodyText)
	for _, chunk := range assemble.Chunks(read, by, size) {
		if err := json.MarshalEncode(enc, chunk, bodyText); err != nil {
			return err
		}
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	_, _ = w.Write(out.Bytes())
	return nil
}

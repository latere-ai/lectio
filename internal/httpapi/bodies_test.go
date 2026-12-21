// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"runtime"
	"strings"
	"testing"
	"time"

	"latere.ai/x/lectio/internal/fetch"
	"latere.ai/x/lectio/internal/run"
)

// An upload that says how long it is is held once, at its own size.
func TestAnUploadIsHeldOnce(t *testing.T) {
	const size = 64 << 20
	s := &Server{bodies: newBodies(size)}
	body := bytes.NewReader(make([]byte, size))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	data, release, err := s.readFile(t.Context(), httptest.NewRecorder(), body, size, size)
	runtime.ReadMemStats(&after)
	if err != nil || len(data) != size {
		t.Fatalf("%d bytes, %v", len(data), err)
	}
	release()
	if spent, most := after.TotalAlloc-before.TotalAlloc, uint64(size+1<<20); spent > most {
		t.Fatalf("%d bytes allocated for a body of %d, over %d", spent, size, most)
	}
}

// arriving is an upload whose body the case sends.
type arriving struct {
	body   *io.PipeWriter
	answer chan int
}

func (e *env) arrive(length int64) *arriving {
	e.t.Helper()
	r, w := io.Pipe()
	req, err := http.NewRequest(http.MethodPost, e.url+"/v1/files?name=notes.txt", r)
	if err != nil {
		e.t.Fatal(err)
	}
	req.ContentLength = length
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("Content-Type", "text/plain")
	a := &arriving{body: w, answer: make(chan int, 1)}
	e.t.Cleanup(func() { _ = w.CloseWithError(io.ErrClosedPipe) })
	go func() {
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			a.answer <- 0
			return
		}
		_ = resp.Body.Close()
		a.answer <- resp.StatusCode
	}()
	return a
}

func (a *arriving) send(t *testing.T, data []byte) {
	t.Helper()
	if _, err := a.body.Write(data); err != nil {
		t.Fatal(err)
	}
}

// Large files that arrive together wait for each other, from a caller or
// from an address, and one that waits too long is told to come again. A
// small file waits for none of them.
func TestLargeFilesWaitForEachOther(t *testing.T) {
	const size = 4 << 20
	text := func(fill string) []byte { return []byte(strings.Repeat(fill, size)) }
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(text("u"))
	}))
	defer origin.Close()
	e := serve(t, func(s *Server, _ *run.Runner) {
		s.Limits.MaxBytes = size
		s.bodies = newBodies(size)
		s.bodies.wait = 50 * time.Millisecond
		s.Fetcher = &fetch.Fetcher{AllowHTTP: true, Permit: func(ap netip.AddrPort) bool { return strings.HasSuffix(origin.URL, ap.String()) }}
	})
	submit := `{"source":{"url":"` + origin.URL + `/notes.txt"}}`

	first := e.arrive(size)
	first.send(t, text("a")[:size/2])
	for name, got := range map[string]reply{
		"an upload":            e.do("POST", "/files?name=b.txt", text("b"), "Content-Type", "text/plain"),
		"a file of an address": e.do("POST", "/parses", submit),
	} {
		if got.status != http.StatusTooManyRequests || got.code(t) != "queue_full" {
			t.Errorf("%s while another is held: %d %s", name, got.status, got.body)
		}
	}
	if got := e.do("POST", "/files?name=c.txt", []byte("small"), "Content-Type", "text/plain"); got.status != http.StatusCreated {
		t.Errorf("a small upload while a large one is held: %d %s", got.status, got.body)
	}
	first.send(t, text("a")[size/2:])
	if status := <-first.answer; status != http.StatusCreated {
		t.Fatalf("the first upload: %d", status)
	}

	// The room is given back, by an upload that was stored, by one that was
	// cut short and by one that was refused.
	cut := e.arrive(size)
	cut.send(t, text("d")[:size/2])
	_ = cut.body.CloseWithError(io.ErrClosedPipe)
	<-cut.answer
	if got := e.do("POST", "/files", append(text("e"), 'e'), "Content-Type", "text/plain"); got.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("an upload over the limit: %d %s", got.status, got.body)
	}
	e.server.bodies.wait = time.Minute
	for _, got := range []reply{
		e.do("POST", "/files?name=b.txt", text("b"), "Content-Type", "text/plain"),
		e.do("POST", "/parses", submit),
	} {
		if got.status != http.StatusCreated && got.status != http.StatusAccepted {
			t.Errorf("after the others: %d %s", got.status, got.body)
		}
	}
}

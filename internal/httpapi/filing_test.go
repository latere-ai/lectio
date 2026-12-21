// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"latere.ai/x/lectio/internal/blob"
	"latere.ai/x/lectio/internal/durable"
	"latere.ai/x/lectio/internal/store"
	"latere.ai/x/lectio/internal/store/postgres"
	"latere.ai/x/lectio/internal/tasks"
	"latere.ai/x/lectio/internal/testservers"
)

// losing is the address of a database that is reached over a connection
// which loses one answer: the first statement given word as an argument is
// run to its end, so what it wrote is committed, and its connection is
// closed in the place of its answer.
func losing(t *testing.T, dsn, word string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	server := u.Host
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	var lost atomic.Bool
	carry := func(client net.Conn) {
		defer func() { _ = client.Close() }()
		up, err := net.Dial("tcp", server)
		if err != nil {
			return
		}
		defer func() { _ = up.Close() }()
		var losing atomic.Bool
		go func() {
			defer func() { _ = up.Close() }()
			buf := make([]byte, 64<<10)
			for {
				n, err := client.Read(buf)
				if err != nil {
					return
				}
				if bytes.Contains(buf[:n], []byte(word)) && lost.CompareAndSwap(false, true) {
					losing.Store(true)
				}
				if _, err := up.Write(buf[:n]); err != nil {
					return
				}
			}
		}()
		buf := make([]byte, 64<<10)
		for {
			n, err := up.Read(buf)
			if err != nil {
				return
			}
			if losing.Load() {
				// The server is ready for another statement, outside of a
				// transaction: this one has committed.
				if bytes.HasSuffix(buf[:n], []byte("Z\x00\x00\x00\x05I")) {
					return
				}
				continue
			}
			if _, err := client.Write(buf[:n]); err != nil {
				return
			}
		}
	}
	go func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			go carry(client)
		}
	}()
	u.Host = l.Addr().String()
	return u.String()
}

// leaving is an object store whose caller leaves as soon as it has stored
// something.
type leaving struct {
	blob.Store
	leave context.CancelFunc
}

func (l *leaving) Put(ctx context.Context, key string, data []byte, contentType string) error {
	defer l.leave()
	return l.Store.Put(ctx, key, data, contentType)
}

// filing is a durable backend over a migrated database at dsn.
func filing(t *testing.T, dsn string, objects blob.Store) *durable.Backend {
	t.Helper()
	settings := tasks.Settings{Pools: []tasks.Pool{{Reader: "stub", MaxInFlight: 8}}, ReadChain: []string{"stub"}}
	st, err := postgres.Open(context.Background(), dsn, postgres.Options{Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return &durable.Backend{Store: st, Objects: objects, Log: slog.New(slog.DiscardHandler)}
}

func migrated(t *testing.T) string {
	t.Helper()
	srv, err := testservers.StartPostgres()
	if err != nil {
		t.Skipf("no container runtime answered, so the durable backend did not run: %v", err)
	}
	dsn := testservers.Database(t, srv)
	if err := postgres.Migrate(context.Background(), dsn); err != nil {
		t.Fatal(err)
	}
	return dsn
}

// A file's row and its object are there together, whatever becomes of the
// answer to the row or of the caller: a row with no object is a file that no
// parse can read and that every later upload of the bytes is given.
func TestAFilesRowAndObjectAreThereTogether(t *testing.T) {
	dsn := migrated(t)
	ctx := context.Background()
	objects := blob.NewMemory()
	keeps := func(what string, b *durable.Backend, f store.File, stored store.File, created bool, err error) {
		t.Helper()
		if err != nil || !created || stored.ID != f.ID {
			t.Fatalf("%s: %+v, %t, %v", what, stored, created, err)
		}
		row, err := b.Store.File(ctx, f.ID)
		if err != nil {
			t.Fatalf("%s: its row: %v", what, err)
		}
		if data, _, err := objects.Get(ctx, row.Key); err != nil || !bytes.Equal(data, f.Data) {
			t.Fatalf("%s: its object is %q, %v", what, data, err)
		}
	}

	f := store.File{ID: "fil_unanswered", Owner: "alice", SHA256: "aa", MediaType: "image/png", Data: []byte("x")}
	b := filing(t, losing(t, dsn, f.ID), objects)
	stored, created, err := b.PutFile(ctx, f)
	keeps("a row whose answer is lost", b, f, stored, created, err)

	f = store.File{ID: "fil_left", Owner: "alice", SHA256: "bb", MediaType: "image/png", Data: []byte("y")}
	left, leave := context.WithCancel(ctx)
	defer leave()
	b = filing(t, dsn, &leaving{Store: objects, leave: leave})
	stored, created, err = b.PutFile(left, f)
	keeps("a caller that left", b, f, stored, created, err)
}

// An upload of bytes whose file is removed at that moment is stored as a new
// file, and is not answered with one that is gone.
func TestAnUploadThatMeetsTheEndOfItsFileIsStoredAnew(t *testing.T) {
	dsn := migrated(t)
	ctx := context.Background()
	b := filing(t, dsn, blob.NewMemory())
	upload := func(id string) (store.File, bool, error) {
		return b.PutFile(ctx, store.File{ID: id, Owner: "alice", SHA256: "aa", MediaType: "image/png", Data: []byte("x"), Retention: time.Hour})
	}
	if _, created, err := upload("fil_old"); err != nil || !created {
		t.Fatalf("the first upload: %t, %v", created, err)
	}

	// The delete is under way: the upload still finds the file and waits
	// for the row it is to keep.
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close(ctx) }()
	tx, err := admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE files SET deleted_at = now() WHERE file_id = 'fil_old'`); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		file    store.File
		created bool
		err     error
	}
	answered := make(chan answer, 1)
	go func() {
		f, created, err := upload("fil_new")
		answered <- answer{f, created, err}
	}()
	for waiting := false; !waiting; time.Sleep(5 * time.Millisecond) {
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND transactionid IS NOT NULL)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := <-answered; got.err != nil || !got.created || got.file.ID != "fil_new" {
		t.Fatalf("the upload: %+v, %t, %v", got.file, got.created, got.err)
	}
}

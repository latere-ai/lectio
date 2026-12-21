// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"errors"
	"io"
	"time"

	"golang.org/x/sync/semaphore"

	"latere.ai/x/lectio/internal/fault"
)

const (
	// freeBody is how much of each body needs no room, so a small upload
	// never waits for a large one.
	freeBody = 1 << 20

	// bodyWait is how long a body waits for room before its request is
	// answered with queue_full.
	bodyWait = 30 * time.Second
)

// bodies is the room a process has for the bytes of the files it is given,
// from when they arrive until they are stored. What the bodies hold past
// the first freeBody of each is at most the size of the largest file, so
// large files that arrive together wait for each other.
type bodies struct {
	size int64
	wait time.Duration
	room *semaphore.Weighted
}

// newBodies has room for one body of size bytes. Zero is no bound.
func newBodies(size int64) *bodies {
	return &bodies{size: size, wait: bodyWait, room: semaphore.NewWeighted(size)}
}

// read reads a body whole, or its first size+1 bytes when it is larger
// than any file may be. declared is how many bytes it has, or below zero
// where nobody said, and then room is taken as the body grows. The caller
// calls release once it holds the bytes no more; after an error there is
// nothing to release.
func (b *bodies) read(ctx context.Context, body io.Reader, declared int64) (data []byte, release func(), err error) {
	var held int64
	free := func() { b.room.Release(held) }
	defer func() {
		if err != nil {
			free()
		}
	}()
	// One byte more than the body has, so its end is seen without growing.
	// With no bound the size is not believed.
	next := declared + 1
	if declared < 0 || b.size == 0 {
		next = freeBody
	}
	if b.size > 0 {
		body = io.LimitReader(body, b.size+1)
	}
	for ; ; next *= 2 {
		if b.size > 0 {
			next = min(next, b.size+2)
		}
		if want := min(next-freeBody, b.size); want > held {
			if err := b.reserve(ctx, want-held); err != nil {
				return nil, nil, err
			}
			held = want
		}
		data = append(make([]byte, 0, next), data...)
		for len(data) < cap(data) {
			n, err := body.Read(data[len(data):cap(data)])
			data = data[:len(data)+n]
			if errors.Is(err, io.EOF) {
				return data, free, nil
			}
			if err != nil {
				return nil, nil, err
			}
		}
	}
}

// reserve takes n bytes of the room, and waits for them when there are
// fewer.
func (b *bodies) reserve(ctx context.Context, n int64) error {
	waiting, cancel := context.WithTimeout(ctx, b.wait)
	defer cancel()
	if err := b.room.Acquire(waiting, n); err != nil {
		return fault.New(fault.QueueFull, "too many large files are arriving at once")
	}
	return nil
}

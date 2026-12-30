// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package metabase

import (
	"context"
	"sync"
	"time"
)

// Snapshot shares ONE bulk read (a list, a permissions graph) between every
// resource that needs it: many Metabase endpoints only return everything, so
// one request per resource means downloading the same list once per resource.
//
// It lives as long as its client, i.e. one provider configuration: Terraform
// starts a new one for each plan and each apply, so nothing outlives a command.
// Whoever writes through the API must Invalidate the snapshots it makes stale.
type Snapshot[T any] struct {
	mu      sync.Mutex
	valid   bool
	readAt  time.Time
	content T

	err      error
	failedAt time.Time
}

// snapshotErrorMaxAge is long enough for the callers that were waiting for a
// failed fetch to get its error, instead of repeating it one after another.
const snapshotErrorMaxAge = time.Second

// Get returns the shared content, fetching it if there is none yet or if it is
// older than maxAge (0 = any age). Concurrent callers wait for a single fetch.
// Those waiting for a fetch that fails get its error; later callers try again.
// The content is shared, so callers must not modify it.
func (s *Snapshot[T]) Get(ctx context.Context, maxAge time.Duration, fetch func(context.Context) (T, error)) (T, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.valid && (maxAge == 0 || time.Since(s.readAt) < maxAge) {
		return s.content, nil
	}
	if s.err != nil && time.Since(s.failedAt) < snapshotErrorMaxAge {
		var zero T
		return zero, s.err
	}

	readAt := time.Now() // before the request: the content is at least this recent
	content, err := fetch(ctx)
	if err != nil {
		var zero T
		s.err, s.failedAt = err, time.Now()
		return zero, err
	}
	s.content, s.readAt, s.valid, s.err = content, readAt, true, nil
	return content, nil
}

// Set replaces the shared content with a newer one the caller already has.
func (s *Snapshot[T]) Set(content T) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.content, s.readAt, s.valid, s.err = content, time.Now(), true, nil
}

// Invalidate makes the next Get fetch again. It waits for a fetch in progress,
// which may have started before the write that makes it stale.
func (s *Snapshot[T]) Invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()

	var zero T
	s.content, s.valid, s.err = zero, false, nil
}

// SharedSnapshot returns the client's snapshot with this name, creating it the
// first time. A name must always be used with the same type.
func SharedSnapshot[T any](m *MetabaseAPIClient, name string) *Snapshot[T] {
	s, _ := m.snapshots.LoadOrStore(name, &Snapshot[T]{})
	return s.(*Snapshot[T]) //nolint:forcetypeassert // one type per name, see above
}

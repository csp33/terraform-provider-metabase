// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package metabase

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSnapshot_concurrentCallersShareOneFetch(t *testing.T) {
	s := &Snapshot[int]{}
	var fetches atomic.Int32
	fetch := func(ctx context.Context) (int, error) {
		time.Sleep(20 * time.Millisecond)
		return int(fetches.Add(1)), ctx.Err()
	}

	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got, err := s.Get(context.Background(), 0, fetch); err != nil || got != 1 {
				t.Errorf("got (%d, %v), want (1, nil)", got, err)
			}
		}()
	}
	wg.Wait()
	if n := fetches.Load(); n != 1 {
		t.Errorf("expected 1 fetch, got %d", n)
	}
}

func TestSnapshot_refetches(t *testing.T) {
	ctx := context.Background()
	s := &Snapshot[int]{}
	n := 0
	fetch := func(ctx context.Context) (int, error) { n++; return n, ctx.Err() }
	want := func(step string, maxAge time.Duration, want int) {
		t.Helper()
		if got, err := s.Get(ctx, maxAge, fetch); err != nil || got != want {
			t.Errorf("%s: got (%d, %v), want %d", step, got, err, want)
		}
	}

	want("first", 0, 1)
	want("kept", 0, 1)
	s.Invalidate()
	want("after Invalidate", 0, 2)
	want("young enough", time.Hour, 2)
	time.Sleep(2 * time.Millisecond)
	want("too old", time.Millisecond, 3)
	s.Set(40)
	want("after Set", time.Hour, 40)
}

// The callers waiting for a fetch that fails must not repeat it one by one.
func TestSnapshot_waitersShareTheError(t *testing.T) {
	s := &Snapshot[int]{}
	boom := errors.New("boom")
	var fetches atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Get(context.Background(), 0, func(context.Context) (int, error) {
				fetches.Add(1)
				time.Sleep(50 * time.Millisecond)
				return 0, boom
			})
			if !errors.Is(err, boom) {
				t.Errorf("got %v, want boom", err)
			}
		}()
	}
	wg.Wait()
	if n := fetches.Load(); n != 1 {
		t.Errorf("expected 1 fetch, got %d", n)
	}
}

func TestSnapshot_errorsAreNotKept(t *testing.T) {
	ctx := context.Background()
	s := &Snapshot[int]{}
	boom := errors.New("boom")
	if _, err := s.Get(ctx, 0, func(context.Context) (int, error) { return 7, boom }); !errors.Is(err, boom) {
		t.Fatalf("got %v, want boom", err)
	}
	if got, err := s.Get(ctx, 0, func(context.Context) (int, error) { return 8, nil }); err != nil || got != 8 {
		t.Errorf("got (%d, %v), want 8", got, err)
	}
}

// A read slower than maxAge must not be repeated by each of those waiting for it.
func TestSnapshot_waitersShareASlowRead(t *testing.T) {
	s := &Snapshot[int]{}
	var fetches atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Get(context.Background(), time.Millisecond, func(context.Context) (int, error) {
				fetches.Add(1)
				time.Sleep(50 * time.Millisecond)
				return 1, nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := fetches.Load(); n != 1 {
		t.Errorf("expected 1 fetch, got %d", n)
	}
}

// A write that ends while an older read is in flight must win.
func TestSnapshot_invalidateDuringFetch(t *testing.T) {
	ctx := context.Background()
	s := &Snapshot[string]{}
	started, release, read := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(read)
		_, _ = s.Get(ctx, 0, func(context.Context) (string, error) {
			close(started)
			<-release
			return "old", nil
		})
	}()
	<-started
	invalidated := make(chan struct{})
	go func() { s.Invalidate(); close(invalidated) }()
	close(release)
	<-read
	<-invalidated
	if got, _ := s.Get(ctx, 0, func(context.Context) (string, error) { return "new", nil }); got != "new" {
		t.Errorf("got %q: the stale read survived the write", got)
	}
}

func TestSharedSnapshot_perClientAndName(t *testing.T) {
	a, b := NewMetabaseAPIClient("http://a", ""), NewMetabaseAPIClient("http://b", "")
	x := SharedSnapshot[int](a, "x")
	if again := SharedSnapshot[int](a, "x"); again != x {
		t.Error("same client and name: expected the same snapshot")
	}
	if x == SharedSnapshot[int](a, "y") || x == SharedSnapshot[int](b, "x") {
		t.Error("another name or client: expected another snapshot")
	}
}

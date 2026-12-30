// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package repositories

import "sync"

// Package-level concurrency control shared across all resources in one provider
// process. Serializes writes that race on an app-computed revision id (data and
// collection graphs, changes to the collection tree; a 409/5xx otherwise) and bounds database
// create/update (heavy connection test and schema sync). Everything else is
// unbounded. Repository retries remain a second layer for inter-process contention.
var (
	permissionsGraphMu sync.Mutex
	collectionGraphMu  sync.Mutex
	collectionTreeMu   sync.Mutex
	databaseWriteSem   = make(chan struct{}, 4)
)

func acquireDatabaseWrite() { databaseWriteSem <- struct{}{} }
func releaseDatabaseWrite() { <-databaseWriteSem }

// WithStableTree runs f while no collection is created, moved or archived by this
// process. For a write that lists the tree first: a collection created in between
// would copy its parent's old permissions and be missing from the write.
func WithStableTree(f func() error) error {
	collectionTreeMu.Lock()
	defer collectionTreeMu.Unlock()
	return f()
}

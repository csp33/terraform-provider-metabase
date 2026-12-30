// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package repositories

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/csp33/terraform-provider-metabase/sdk/metabase"
)

type collectionGraph struct {
	Revision int                          `json:"revision"`
	Groups   map[string]map[string]string `json:"groups"`
}

// collectionTreeMaxAge bounds how old the shared list of collections may be when
// expanding a write: a collection created meanwhile in the UI would be missed.
const collectionTreeMaxAge = 10 * time.Second

type CollectionPermissionRepository struct {
	client *metabase.MetabaseAPIClient
	graph  *metabase.Snapshot[*collectionGraph]
	// revision is the last known revision of the graph: enough to write, without
	// reading the whole graph again. Metabase rejects a stale one with a 409.
	revision *metabase.Snapshot[int]
}

func NewCollectionPermissionRepository(client *metabase.MetabaseAPIClient) *CollectionPermissionRepository {
	return &CollectionPermissionRepository{
		client:   client,
		graph:    metabase.SharedSnapshot[*collectionGraph](client, "collection graph"),
		revision: metabase.SharedSnapshot[int](client, "collection graph revision"),
	}
}

func (r *CollectionPermissionRepository) get(ctx context.Context) (*collectionGraph, error) {
	resp, err := r.client.Get(ctx, "/api/collection/graph")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var g collectionGraph
	if err := json.NewDecoder(resp.Body).Decode(&g); err != nil {
		return nil, fmt.Errorf("failed to decode collection graph: %w", err)
	}
	return &g, nil
}

// Get returns a group's permission on a collection; found is false when there is
// no grant ("none" or absent). The graph is shared: Metabase computes it whole
// (seconds on a large instance) and has no endpoint for one edge.
func (r *CollectionPermissionRepository) Get(ctx context.Context, groupId string, collectionId string) (permission string, found bool, err error) {
	g, err := r.graph.Get(ctx, 0, r.get)
	if err != nil {
		return "", false, err
	}
	perm, ok := g.Groups[groupId][collectionId]
	if !ok || perm == "none" {
		return "", false, nil
	}
	return perm, true, nil
}

// Set applies a permission ("read"/"write"/"none") for the group/collection edge.
func (r *CollectionPermissionRepository) Set(ctx context.Context, groupId string, collectionId string, permission string) error {
	return r.SetMany(ctx, groupId, []string{collectionId}, permission)
}

// SetMany applies the same permission to every collection in ONE graph PUT
// (single revision bump, no half-applied subtree). Used by `propagate`.
func (r *CollectionPermissionRepository) SetMany(ctx context.Context, groupId string, collectionIds []string, permission string) error {
	edges := make(map[string]string, len(collectionIds))
	for _, id := range collectionIds {
		edges[id] = permission
	}
	return r.SetEdges(ctx, groupId, edges)
}

// SetEdges applies a permission per collection (collection id => "read", "write"
// or "none") in ONE graph PUT. Edges not listed are left as they are.
func (r *CollectionPermissionRepository) SetEdges(ctx context.Context, groupId string, edges map[string]string) error {
	return r.SetEdgesOf(ctx, groupId, func() (map[string]string, error) { return edges, nil })
}

// SetEdgesOf is SetEdges for edges that depend on the collection tree. They are
// worked out after knowing the revision they are written on, and again if Metabase
// rejects it: creating a collection makes a new revision, so one created meanwhile
// (e.g. in the UI) is never missing from the write.
func (r *CollectionPermissionRepository) SetEdgesOf(ctx context.Context, groupId string, edgesOf func() (map[string]string, error)) error {
	// Serialize in-process: writes race on the shared revision id.
	collectionGraphMu.Lock()
	defer collectionGraphMu.Unlock()
	// Even after an error: the write may have reached Metabase.
	defer r.graph.Invalidate()

	for attempt := 1; ; attempt++ {
		revision, err := r.revision.Get(ctx, 0, func(ctx context.Context) (int, error) {
			g, err := r.get(ctx)
			if err != nil {
				return 0, err
			}
			// Lists read before this revision may miss a collection it has.
			collectionList(r.client, false).Invalidate()
			collectionList(r.client, true).Invalidate()
			return g.Revision, nil
		})
		if err != nil {
			return err
		}
		edges, err := edgesOf()
		if err != nil {
			return err
		}
		r.revision.Invalidate() // spent: only a successful write tells the next one

		err = r.put(ctx, revision, groupId, edges)
		if err == nil {
			return nil
		}
		if attempt < graphMaxAttempts && isRetryableGraphError(err) {
			time.Sleep(time.Duration(attempt) * 100 * time.Millisecond)
			continue
		}
		return err
	}
}

// put writes the edges and keeps the new revision for the next write.
//
// skip-graph only changes the RESPONSE: the new revision instead of the whole
// graph, which takes Metabase seconds to compute on a large instance. The
// revision check stays on (that is `force`, not used here). Versions without the
// parameter ignore it and answer with the graph, revision included.
func (r *CollectionPermissionRepository) put(ctx context.Context, revision int, groupId string, edges map[string]string) error {
	body := map[string]any{
		"revision": revision,
		"groups":   map[string]any{groupId: edges},
	}
	resp, err := r.client.Put(ctx, "/api/collection/graph?skip-graph=true", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// The write is done. Without a usable revision, the next write reads it again.
	var res struct {
		Revision *int `json:"revision"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err == nil && res.Revision != nil {
		r.revision.Set(*res.Revision)
	}
	return nil
}

// listedCollection is the subset of /api/collection items we need. Id is `any`
// because the listing includes the virtual root collection with id "root".
type listedCollection struct {
	Id              any    `json:"id"`
	Location        string `json:"location"`
	PersonalOwnerId *int   `json:"personal_owner_id"`
	Type            string `json:"type"`
	Archived        bool   `json:"archived"`
}

// list returns every active (or every archived) collection, shared between resources.
func (r *CollectionPermissionRepository) list(ctx context.Context, archived bool) ([]listedCollection, error) {
	return collectionList(r.client, archived).Get(ctx, collectionTreeMaxAge, func(ctx context.Context) ([]listedCollection, error) {
		path := "/api/collection"
		if archived {
			path += "?archived=true"
		}
		resp, err := r.client.Get(ctx, path)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		var cols []listedCollection
		if err := json.NewDecoder(resp.Body).Decode(&cols); err != nil {
			return nil, fmt.Errorf("failed to decode collection list: %w", err)
		}
		return cols, nil
	})
}

func collectionList(client *metabase.MetabaseAPIClient, archived bool) *metabase.Snapshot[[]listedCollection] {
	if archived {
		return metabase.SharedSnapshot[[]listedCollection](client, "archived collections")
	}
	return metabase.SharedSnapshot[[]listedCollection](client, "collections")
}

// invalidateCollections drops what a collection write makes stale: the lists, and
// the graph with its revision (a new collection copies its parent's permissions).
func invalidateCollections(client *metabase.MetabaseAPIClient) {
	collectionList(client, false).Invalidate()
	collectionList(client, true).Invalidate()
	metabase.SharedSnapshot[*collectionGraph](client, "collection graph").Invalidate()
	metabase.SharedSnapshot[int](client, "collection graph revision").Invalidate()
}

// Descendant is a collection below another one, at any depth.
type Descendant struct {
	Id string
	// Ancestors are its parents up to the root, outermost first.
	Ancestors []string
	Archived  bool
}

// Descendants returns every collection under collectionId (any depth), excluding
// personal collections (and what they hold), the Trash and the virtual root. For
// collectionId "root" that is every non-personal collection. Archived descendants
// are included only when includeArchived is true: grants must not touch the Trash
// (restore recovers a collection's own permissions), but a revoke (Delete with
// propagate) must reach it so no access survives there.
func (r *CollectionPermissionRepository) Descendants(ctx context.Context, collectionId string, includeArchived bool) ([]Descendant, error) {
	active, err := r.list(ctx, false)
	if err != nil {
		return nil, err
	}
	var trashed []listedCollection
	if includeArchived {
		if trashed, err = r.list(ctx, true); err != nil {
			return nil, err
		}
	}

	personal := map[string]bool{}
	for _, c := range slices.Concat(active, trashed) {
		if id, ok := c.Id.(float64); ok && c.PersonalOwnerId != nil {
			personal[strconv.Itoa(int(id))] = true
		}
	}

	var out []Descendant
	for _, archived := range []bool{false, true} {
		cols := active
		if archived {
			cols = trashed
		}
		for _, c := range cols {
			id, ok := c.Id.(float64) // skips the virtual root ("root")
			if !ok || c.PersonalOwnerId != nil {
				continue
			}
			// Some 0.50 versions list the archived ones among the active ones.
			if c.Archived && !archived {
				continue
			}
			// The archived listing includes the Trash collection itself, whose
			// permissions Metabase refuses to edit (500).
			if c.Type == "trash" {
				continue
			}
			// location is the ancestor chain, e.g. "/10/24/": descendant iff one
			// of its segments is collectionId. Everything hangs from the root.
			ancestors := strings.FieldsFunc(c.Location, func(r rune) bool { return r == '/' })
			if collectionId != "root" && !slices.Contains(ancestors, collectionId) {
				continue
			}
			if slices.ContainsFunc(ancestors, func(a string) bool { return personal[a] }) {
				continue
			}
			out = append(out, Descendant{Id: strconv.Itoa(int(id)), Ancestors: ancestors, Archived: archived})
		}
	}
	return out, nil
}

// PropagatedEdges returns the permission of every ACTIVE descendant when
// permission is propagated with overrides (collection id => permission): each
// one gets that of the nearest collection above it, itself included, that has an
// override, or else the propagated one. Archived descendants are left out: a
// restored collection recovers its own permissions.
func PropagatedEdges(descendants []Descendant, permission string, overrides map[string]string) map[string]string {
	edges := make(map[string]string, len(descendants))
	for _, d := range descendants {
		if d.Archived {
			continue
		}
		edges[d.Id] = permission
		if own, ok := overrides[d.Id]; ok {
			edges[d.Id] = own
			continue
		}
		for _, ancestor := range slices.Backward(d.Ancestors) {
			if inherited, ok := overrides[ancestor]; ok {
				edges[d.Id] = inherited
				break
			}
		}
	}
	return edges
}

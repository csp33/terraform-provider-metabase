// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package repositories

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/csp33/terraform-provider-metabase/sdk/metabase"
)

// fakeMetabase is the part of the Metabase API these tests need. It counts the
// requests, so that a test can assert how many a set of operations costs.
type fakeMetabase struct {
	*httptest.Server
	mu          sync.Mutex
	calls       map[string]int // "METHOD path?query"
	revision    int
	graph       map[string]map[string]string // group => collection => permission
	collections []map[string]any
	users       map[int]map[string]any
	hiddenUsers map[int]bool // served by id, missing from the list
	groups      map[int]string
	memberships map[int][2]int // id => user, group
	nextId      int
	oldVersion  bool             // answers every graph PUT with the whole graph
	listsTrash  bool             // some 0.50 versions: the active listing has the archived ones too
	fail        func(string) int // "METHOD path" => status to fail with, or 0
}

func newFakeMetabase(t *testing.T) (*fakeMetabase, *metabase.MetabaseAPIClient) {
	t.Helper()
	f := &fakeMetabase{
		calls: map[string]int{}, revision: 100, graph: map[string]map[string]string{},
		users: map[int]map[string]any{}, hiddenUsers: map[int]bool{}, groups: map[int]string{},
		memberships: map[int][2]int{}, nextId: 1000,
	}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f, metabase.NewMetabaseAPIClient(f.URL, "key")
}

func (f *fakeMetabase) serve(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[req.Method+" "+req.URL.RequestURI()]++
	op := req.Method + " " + req.URL.Path
	if f.fail != nil {
		if status := f.fail(op); status != 0 {
			http.Error(w, "injected", status)
			return
		}
	}
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	id, _ := strconv.Atoi(req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:])

	switch {
	case op == "GET /api/collection/graph":
		answer(map[string]any{"revision": f.revision, "groups": f.graph})
	case op == "PUT /api/collection/graph":
		var body struct {
			Revision int                          `json:"revision"`
			Groups   map[string]map[string]string `json:"groups"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		if body.Revision != f.revision {
			http.Error(w, "stale revision", http.StatusConflict)
			return
		}
		changed := false
		for g, edges := range body.Groups {
			if f.graph[g] == nil {
				f.graph[g] = map[string]string{}
			}
			for c, p := range edges {
				changed = changed || f.graph[g][c] != p
				f.graph[g][c] = p
			}
		}
		if changed { // as Metabase: a write that changes nothing keeps the revision
			f.revision++
		}
		res := map[string]any{"revision": f.revision}
		if f.oldVersion || req.URL.Query().Get("skip-graph") != "true" {
			res["groups"] = f.graph
		}
		answer(res)
	case op == "GET /api/collection":
		out := []map[string]any{}
		for _, c := range f.collections {
			archived, _ := c["archived"].(bool)
			if wantArchived := req.URL.Query().Get("archived") == "true"; archived == wantArchived || (f.listsTrash && !wantArchived) {
				out = append(out, c)
			}
		}
		answer(out)
	case op == "POST /api/collection":
		f.nextId++
		c := map[string]any{"id": f.nextId, "location": "/1/"}
		f.collections = append(f.collections, c)
		for _, edges := range f.graph { // copies its parent's permissions, in a new revision
			edges[strconv.Itoa(f.nextId)] = edges["1"]
		}
		f.revision++
		answer(c)
	case op == "GET /api/user":
		data := []any{}
		for _, id := range slices.Sorted(maps.Keys(f.users)) {
			if !f.hiddenUsers[id] {
				data = append(data, f.users[id])
			}
		}
		limit, _ := strconv.Atoi(req.URL.Query().Get("limit"))
		offset, _ := strconv.Atoi(req.URL.Query().Get("offset"))
		data = data[min(offset, len(data)):]
		answer(map[string]any{"data": data[:min(limit, len(data))]})
	case strings.HasPrefix(op, "GET /api/user/"):
		if u, ok := f.users[id]; ok {
			answer(u)
			return
		}
		http.Error(w, "Not found.", http.StatusNotFound)
	case strings.HasPrefix(op, "PUT /api/user/"):
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		for k, v := range body {
			f.users[id][k] = v
		}
		answer(f.users[id])
	case op == "GET /api/permissions/group":
		out := []any{}
		for id, name := range f.groups {
			out = append(out, map[string]any{"id": id, "name": name})
		}
		answer(out)
	case strings.HasPrefix(op, "GET /api/permissions/group/"):
		http.Error(w, "Not found.", http.StatusNotFound)
	case op == "GET /api/permissions/membership":
		out := map[string][]any{}
		for mid, m := range f.memberships {
			u := strconv.Itoa(m[0])
			out[u] = append(out[u], map[string]any{"membership_id": mid, "user_id": m[0], "group_id": m[1]})
		}
		answer(out)
	case op == "POST /api/permissions/membership":
		var body map[string]string
		_ = json.NewDecoder(req.Body).Decode(&body)
		u, _ := strconv.Atoi(body["user_id"])
		g, _ := strconv.Atoi(body["group_id"])
		out := []any{}
		for _, m := range f.memberships {
			if m == [2]int{u, g} {
				http.Error(w, "duplicate key", http.StatusInternalServerError)
				return
			}
		}
		f.nextId++
		f.memberships[f.nextId] = [2]int{u, g}
		for mid, m := range f.memberships {
			if m[1] == g {
				out = append(out, map[string]any{"membership_id": mid, "user_id": m[0], "group_id": g})
			}
		}
		answer(out)
	case strings.HasPrefix(op, "DELETE /api/permissions/membership/"):
		delete(f.memberships, id)
	default:
		http.Error(w, "unexpected "+op, http.StatusTeapot)
	}
}

// expectCalls fails unless exactly these requests were made; it then resets the count.
func (f *fakeMetabase) expectCalls(t *testing.T, want map[string]int) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if fmt.Sprint(f.calls) != fmt.Sprint(want) { // maps print sorted by key
		t.Errorf("requests:\n got %v\nwant %v", f.calls, want)
	}
	f.calls = map[string]int{}
}

const (
	getGraph = "GET /api/collection/graph"
	putGraph = "PUT /api/collection/graph?skip-graph=true"
	getTree  = "GET /api/collection"
	getTrash = "GET /api/collection?archived=true"
	getUsers = "GET /api/user?status=all&limit=1000&offset=0"
	getMembs = "GET /api/permissions/membership"
	addMemb  = "POST /api/permissions/membership"
)

func TestCollectionPermission_readsShareOneGraph(t *testing.T) {
	f, client := newFakeMetabase(t)
	f.graph["5"] = map[string]string{"1": "read", "2": "none"}

	var wg sync.WaitGroup
	for range 30 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A repository per resource, as the provider does: the client is what they share.
			repo := NewCollectionPermissionRepository(client)
			if p, found, err := repo.Get(context.Background(), "5", "1"); err != nil || !found || p != "read" {
				t.Errorf("got (%q, %t, %v)", p, found, err)
			}
			if _, found, err := repo.Get(context.Background(), "5", "2"); err != nil || found {
				t.Errorf("none must read as not found: (%t, %v)", found, err)
			}
		}()
	}
	wg.Wait()
	f.expectCalls(t, map[string]int{getGraph: 1})
}

func TestCollectionPermission_writesReuseTheRevision(t *testing.T) {
	for _, oldVersion := range []bool{false, true} {
		t.Run(fmt.Sprintf("oldVersion=%t", oldVersion), func(t *testing.T) {
			ctx := context.Background()
			f, client := newFakeMetabase(t)
			f.oldVersion = oldVersion
			repo := NewCollectionPermissionRepository(client)
			if _, _, err := repo.Get(ctx, "5", "4"); err != nil { // the graph the writes make stale
				t.Fatal(err)
			}

			for i := range 10 {
				if err := repo.Set(ctx, "5", strconv.Itoa(i), "read"); err != nil {
					t.Fatal(err)
				}
			}
			// Changes nothing, so the revision stays: the next write must still work.
			if err := repo.Set(ctx, "5", "3", "read"); err != nil {
				t.Fatal(err)
			}
			if err := repo.SetEdges(ctx, "5", map[string]string{"3": "none", "4": "write"}); err != nil {
				t.Fatal(err)
			}
			f.expectCalls(t, map[string]int{getGraph: 2, putGraph: 12})

			// A read after a write sees it.
			if p, _, err := repo.Get(ctx, "5", "4"); err != nil || p != "write" {
				t.Errorf("got (%q, %v), want write", p, err)
			}
		})
	}
}

func TestCollectionPermission_staleRevisionIsReadAgain(t *testing.T) {
	ctx := context.Background()
	f, client := newFakeMetabase(t)
	repo := NewCollectionPermissionRepository(client)
	if err := repo.Set(ctx, "5", "1", "read"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.revision += 7 // someone edits permissions in the UI
	f.mu.Unlock()
	if err := repo.Set(ctx, "5", "2", "read"); err != nil {
		t.Fatal(err)
	}
	f.expectCalls(t, map[string]int{getGraph: 2, putGraph: 3})
}

func TestCollectionPermission_writeErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("a 5xx is retried with a fresh revision", func(t *testing.T) {
		f, client := newFakeMetabase(t)
		failures := 2
		f.fail = func(op string) int {
			if op == "PUT /api/collection/graph" && failures > 0 {
				failures--
				return 500
			}
			return 0
		}
		if err := NewCollectionPermissionRepository(client).Set(ctx, "5", "1", "read"); err != nil {
			t.Fatal(err)
		}
		f.expectCalls(t, map[string]int{getGraph: 3, putGraph: 3})
	})

	t.Run("a 4xx is not", func(t *testing.T) {
		f, client := newFakeMetabase(t)
		f.fail = func(op string) int {
			if op == "PUT /api/collection/graph" {
				return 400
			}
			return 0
		}
		var badRequest *metabase.BadRequestError
		if err := NewCollectionPermissionRepository(client).Set(ctx, "5", "1", "read"); !errors.As(err, &badRequest) {
			t.Fatalf("got %v", err)
		}
		f.expectCalls(t, map[string]int{getGraph: 1, putGraph: 1})
	})
}

func TestCollectionPermission_descendantsShareTheTree(t *testing.T) {
	ctx := context.Background()
	f, client := newFakeMetabase(t)
	owner := 9
	f.collections = []map[string]any{
		{"id": "root"},
		{"id": 1, "location": "/"},
		{"id": 2, "location": "/1/"},
		{"id": 3, "location": "/1/2/"},
		{"id": 11, "location": "/"}, // not under 1, although "11" starts with "1"
		{"id": 12, "location": "/11/"},
		{"id": 20, "location": "/", "personal_owner_id": owner},
		{"id": 21, "location": "/20/"}, // inside a personal one
		{"id": 30, "location": "/1/", "archived": true},
		{"id": 31, "location": "/", "archived": true, "type": "trash"},
		{"id": 32, "location": "/20/", "archived": true}, // archived, inside an active personal one
	}
	repo := NewCollectionPermissionRepository(client)
	check := func(id string, archived bool, want string) {
		t.Helper()
		descendants, err := repo.Descendants(ctx, id, archived)
		got := []string{}
		for _, d := range descendants {
			got = append(got, d.Id)
		}
		if err != nil || fmt.Sprint(got) != want {
			t.Errorf("descendants of %s (archived %t): got (%v, %v), want %s", id, archived, got, err, want)
		}
	}
	for range 5 {
		check("1", false, "[2 3]")
		check("1", true, "[2 3 30]")
		check("2", false, "[3]")
		check("root", false, "[1 2 3 11 12]")
		check("root", true, "[1 2 3 11 12 30]")
	}
	f.expectCalls(t, map[string]int{getTree: 1, getTrash: 1})

	// A collection created in the same run is seen.
	created, err := NewCollectionRepository(client).Create(ctx, "new", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	check("1", false, fmt.Sprintf("[2 3 %d]", created.Id))

	f.mu.Lock()
	f.listsTrash = true
	f.mu.Unlock()
	invalidateCollections(client)
	check("1", false, fmt.Sprintf("[2 3 %d]", created.Id))
	check("1", true, fmt.Sprintf("[2 3 %d 30]", created.Id))
}

// A collection created in the UI between listing the tree and writing must be in the
// write: it copied the permission its parent had.
func TestCollectionPermission_createdInTheUIDuringAWrite(t *testing.T) {
	ctx := context.Background()
	for _, firstWrite := range []bool{true, false} {
		t.Run(fmt.Sprintf("firstWrite=%t", firstWrite), func(t *testing.T) {
			f, client := newFakeMetabase(t)
			f.collections = []map[string]any{{"id": 1, "location": "/"}}
			f.graph["5"] = map[string]string{"1": "read"}
			repo := NewCollectionPermissionRepository(client)
			if firstWrite { // the list is older than the revision
				if _, err := repo.Descendants(ctx, "1", false); err != nil {
					t.Fatal(err)
				}
			} else if err := repo.Set(ctx, "6", "1", "read"); err != nil {
				t.Fatal(err)
			}

			created := false
			create := func() {
				resp, err := http.Post(f.URL+"/api/collection", "application/json", strings.NewReader("{}"))
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				created = true
			}
			if firstWrite {
				create()
			}
			err := repo.SetEdgesOf(ctx, "5", func() (map[string]string, error) {
				descendants, err := repo.Descendants(ctx, "1", false)
				if err != nil {
					return nil, err
				}
				if !created {
					create()
				}
				edges := PropagatedEdges(descendants, "none", nil)
				edges["1"] = "none"
				return edges, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if perm, found, err := repo.Get(ctx, "5", strconv.Itoa(f.nextId)); err != nil || found {
				t.Errorf("got (%q, %v), want no access", perm, err)
			}
		})
	}
}

// A collection created while its parent's permission is being written must end up
// with the new one: either it is in the write, or it copies it afterwards.
func TestWithStableTree_createDuringAWrite(t *testing.T) {
	ctx := context.Background()
	f, client := newFakeMetabase(t)
	f.collections = []map[string]any{{"id": 1, "location": "/"}}
	f.graph["5"] = map[string]string{"1": "read"}
	repo := NewCollectionPermissionRepository(client)

	created := make(chan string, 1)
	err := WithStableTree(func() error {
		descendants, err := repo.Descendants(ctx, "1", false)
		if err != nil {
			return err
		}
		go func() {
			c, err := NewCollectionRepository(client).Create(ctx, "new", nil, nil)
			if err != nil {
				t.Error(err)
				created <- ""
				return
			}
			created <- strconv.Itoa(c.Id)
		}()
		time.Sleep(50 * time.Millisecond) // enough for the create to get in, if it could
		edges := PropagatedEdges(descendants, "none", nil)
		edges["1"] = "none"
		return repo.SetEdges(ctx, "5", edges)
	})
	if err != nil {
		t.Fatal(err)
	}
	id := <-created
	if perm, found, err := repo.Get(ctx, "5", id); err != nil || found {
		t.Errorf("collection %s created during the write: got (%q, %v), want no access", id, perm, err)
	}
	// Creating a collection makes a new revision: the next write does not waste a PUT on the old one.
	if err := repo.Set(ctx, "5", "1", "read"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if n := f.calls[putGraph]; n != 2 {
		t.Errorf("expected 2 graph PUTs, got %d", n)
	}
}

func TestUser_sharedList(t *testing.T) {
	ctx := context.Background()
	f, client := newFakeMetabase(t)
	for id := 1; id <= 20; id++ {
		f.users[id] = map[string]any{"id": id, "email": fmt.Sprintf("u%d@example.com", id), "is_active": id%2 == 0}
	}
	f.hiddenUsers[20] = true
	repo := NewUserRepository(client)
	for id := 1; id <= 20; id++ {
		u, err := repo.GetShared(ctx, strconv.Itoa(id))
		if err != nil || u.Id != id || u.IsActive != (id%2 == 0) {
			t.Errorf("user %d: got (%+v, %v)", id, u, err)
		}
	}
	var notFound *metabase.NotFoundError
	if _, err := repo.GetShared(ctx, "21"); !errors.As(err, &notFound) {
		t.Errorf("missing user: got %v, want a not found error", err)
	}
	f.expectCalls(t, map[string]int{getUsers: 1, "GET /api/user/20": 1, "GET /api/user/21": 1})

	name := "Ada"
	if _, err := repo.Update(ctx, "2", nil, &name, nil, nil); err != nil {
		t.Fatal(err)
	}
	if u, err := repo.GetShared(ctx, "2"); err != nil || u.FirstName != name {
		t.Errorf("after an update: got (%+v, %v)", u, err)
	}
}

func TestUser_sharedListInPages(t *testing.T) {
	ctx := context.Background()
	for _, users := range []int{usersPageSize, 2*usersPageSize + 1} {
		f, client := newFakeMetabase(t)
		for id := 1; id <= users; id++ {
			f.users[id] = map[string]any{"id": id}
		}
		repo := NewUserRepository(client)
		for _, id := range []int{1, usersPageSize, users} {
			if u, err := repo.GetShared(ctx, strconv.Itoa(id)); err != nil || u.Id != id {
				t.Errorf("user %d of %d: got (%+v, %v)", id, users, u, err)
			}
		}
		want := map[string]int{}
		for offset := 0; offset <= users; offset += usersPageSize {
			want[fmt.Sprintf("GET /api/user?status=all&limit=%d&offset=%d", usersPageSize, offset)] = 1
		}
		f.expectCalls(t, want)
	}
}

func TestPermissionGroup_sharedList(t *testing.T) {
	ctx := context.Background()
	f, client := newFakeMetabase(t)
	f.groups = map[int]string{1: "All Users", 2: "Administrators", 3: "tf_x"}
	repo := NewPermissionGroupRepository(client)
	for id, name := range f.groups {
		if g, err := repo.GetShared(ctx, strconv.Itoa(id)); err != nil || g.Name != name {
			t.Errorf("group %d: got (%+v, %v)", id, g, err)
		}
	}
	var notFound *metabase.NotFoundError
	if _, err := repo.GetShared(ctx, "4"); !errors.As(err, &notFound) {
		t.Errorf("missing group: got %v, want a not found error", err)
	}
	f.expectCalls(t, map[string]int{"GET /api/permissions/group": 1, "GET /api/permissions/group/4": 1})
}

func TestMembership_oneListPerRun(t *testing.T) {
	ctx := context.Background()
	f, client := newFakeMetabase(t)
	f.memberships[1] = [2]int{10, 5}
	repo := NewUserPermissionGroupMembershipRepository(client)

	var last string
	for user := 11; user <= 20; user++ {
		m, err := repo.Create(ctx, strconv.Itoa(user), "5")
		if err != nil || m.UserId != user {
			t.Fatalf("got (%+v, %v)", m, err)
		}
		last = strconv.Itoa(m.MembershipId)
	}
	f.expectCalls(t, map[string]int{getMembs: 1, addMemb: 10})

	// Created after the list was read, and still found.
	if m, err := repo.Get(ctx, last); err != nil || m.UserId != 20 {
		t.Errorf("got (%+v, %v)", m, err)
	}
	var notFound *metabase.NotFoundError
	if _, err := repo.Get(ctx, "999"); !errors.As(err, &notFound) {
		t.Errorf("got %v, want a not found error", err)
	}
}

func TestMembership_createErrors(t *testing.T) {
	f, client := newFakeMetabase(t)
	posted := false
	f.fail = func(op string) int {
		switch op {
		case "POST /api/permissions/membership":
			posted = true
			return 400
		case "GET /api/permissions/membership":
			if posted {
				return 502
			}
		}
		return 0
	}
	// The reason is the first error, not that of looking for one.
	var badRequest *metabase.BadRequestError
	if _, err := NewUserPermissionGroupMembershipRepository(client).Create(context.Background(), "10", "5"); !errors.As(err, &badRequest) {
		t.Errorf("got %v, want the error of the write", err)
	}
}

func TestMembership_missingOnesShareTheList(t *testing.T) {
	f, client := newFakeMetabase(t)
	f.fail = func(op string) int { time.Sleep(20 * time.Millisecond); return 0 }
	repo := NewUserPermissionGroupMembershipRepository(client)
	var wg sync.WaitGroup
	for id := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var notFound *metabase.NotFoundError
			if _, err := repo.Get(context.Background(), strconv.Itoa(id)); !errors.As(err, &notFound) {
				t.Errorf("got %v, want a not found error", err)
			}
		}()
	}
	wg.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	if n := f.calls[getMembs]; n > 3 { // the shared one, and one or two for those it does not have
		t.Errorf("expected at most 3 lists, got %d", n)
	}
}

func TestMembership_duplicates(t *testing.T) {
	ctx := context.Background()
	f, client := newFakeMetabase(t)
	f.memberships[1] = [2]int{10, 5}
	repo := NewUserPermissionGroupMembershipRepository(client)
	expectHint := func(user, id string) {
		t.Helper()
		_, err := repo.Create(ctx, user, "5")
		if err == nil || !strings.Contains(err.Error(), "membership id "+id+")") {
			t.Errorf("user %s: got %v, want the import hint for %s", user, err, id)
		}
	}
	expectHint("10", "1")

	// Added in the UI after the shared list was read: Metabase rejects it, same hint.
	f.mu.Lock()
	f.memberships[2] = [2]int{11, 5}
	f.mu.Unlock()
	expectHint("11", "2")

	// Removed and added again in one run (a replaced membership).
	if err := repo.Delete(ctx, "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Create(ctx, "10", "5"); err != nil {
		t.Errorf("after deleting it: %v", err)
	}

	// Removed by a cascade (its group or user was deleted) the shared list does not know of.
	f.mu.Lock()
	delete(f.memberships, 2)
	f.mu.Unlock()
	if _, err := repo.Create(ctx, "11", "5"); err != nil {
		t.Errorf("after a cascade: %v", err)
	}
}

// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"fmt"
	"math/rand"
	"regexp"
	"strings"
	"testing"

	"github.com/csp33/terraform-provider-metabase/sdk/metabase/repositories"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

func TestCollectionOverridesValidator(t *testing.T) {
	str := func(s string) attr.Value { return types.StringValue(s) }
	for name, tc := range map[string]struct {
		overrides map[string]attr.Value
		wantError string
	}{
		"valid":          {map[string]attr.Value{"1": str("none"), "20": str("read"), "300": str("write")}, ""},
		"unknown value":  {map[string]attr.Value{"1": types.StringUnknown()}, ""},
		"empty":          {map[string]attr.Value{}, ""},
		"wrong value":    {map[string]attr.Value{"1": str("deny")}, "must be one of"},
		"null value":     {map[string]attr.Value{"1": types.StringNull()}, "has no value"},
		"root":           {map[string]attr.Value{"root": str("none")}, "numeric collection id"},
		"leading zero":   {map[string]attr.Value{"015": str("none")}, "numeric collection id"},
		"number and dot": {map[string]attr.Value{"15.0": str("none")}, "numeric collection id"},
	} {
		t.Run(name, func(t *testing.T) {
			resp := &validator.MapResponse{}
			collectionOverridesValidator{}.ValidateMap(context.Background(), validator.MapRequest{
				Path:        path.Root("overrides"),
				ConfigValue: types.MapValueMust(types.StringType, tc.overrides),
			}, resp)
			got := fmt.Sprint(resp.Diagnostics)
			if tc.wantError == "" && resp.Diagnostics.HasError() || !strings.Contains(got, tc.wantError) {
				t.Errorf("got %s, want error %q", got, tc.wantError)
			}
		})
	}
	for _, m := range []types.Map{types.MapNull(types.StringType), types.MapUnknown(types.StringType)} {
		resp := &validator.MapResponse{}
		collectionOverridesValidator{}.ValidateMap(context.Background(), validator.MapRequest{ConfigValue: m}, resp)
		if resp.Diagnostics.HasError() {
			t.Errorf("%s: %v", m, resp.Diagnostics)
		}
	}
}

func TestCheckOverrides(t *testing.T) {
	descendants := []repositories.Descendant{{Id: "2"}, {Id: "3", Archived: true}, {Id: "4"}}
	archived, err := checkOverrides("1", []string{"2", "3"}, descendants)
	if err != nil || fmt.Sprint(archived) != "[3]" {
		t.Errorf("got (%v, %v), want ([3], nil)", archived, err)
	}
	if _, err = checkOverrides("1", []string{"2", "8", "9"}, descendants); err == nil || !strings.Contains(err.Error(), "not a sub-collection of 1") || !strings.Contains(err.Error(), "8, 9") {
		t.Errorf("got %v, want an error naming 8 and 9", err)
	}
}

// The tree of the acceptance tests:
//
//	top
//	├── a ── a1
//	└── b ── b1
//	     └── b2 ── b3
var overridesTree = []struct{ name, parent string }{
	{"top", ""}, {"a", "top"}, {"a1", "a"}, {"b", "top"}, {"b1", "b"}, {"b2", "b"}, {"b3", "b2"},
}

func TestUnnamedChanges(t *testing.T) {
	tree := []repositories.Descendant{
		{Id: "2", Ancestors: []string{"1"}},
		{Id: "3", Ancestors: []string{"1", "2"}},
		{Id: "4", Ancestors: []string{"1"}},
		{Id: "5", Ancestors: []string{"1", "4"}},
		{Id: "6", Ancestors: []string{"1"}, Archived: true},
	}
	propagated := func(permission string, overrides map[string]string) map[string]string {
		return repositories.PropagatedEdges(tree, permission, overrides)
	}
	read := propagated("read", nil)
	for name, tc := range map[string]struct {
		live, given, planned, overrides map[string]string
		want                            string
	}{
		"as given":                     {live: read, given: read, planned: propagated("write", nil), want: "[]"},
		"moved in with a sub-folder":   {live: map[string]string{"2": "none", "3": "none", "4": "read", "5": "read"}, given: read, planned: read, want: "[2 (none -> read)]"},
		"already as planned":           {live: map[string]string{"2": "write", "3": "write", "4": "read", "5": "read"}, given: read, planned: propagated("write", nil), want: "[]"},
		"another change below":         {live: map[string]string{"2": "none", "3": "write", "4": "read", "5": "read"}, given: read, planned: read, want: "[2 (none -> read) 3 (write -> read)]"},
		"named, but not what it holds": {live: map[string]string{"2": "read", "3": "read", "4": "write", "5": "write"}, given: read, planned: propagated("read", map[string]string{"4": "none"}), overrides: map[string]string{"4": "none"}, want: "[5 (write -> none)]"},
	} {
		if got := fmt.Sprint(unnamedChanges(tree, tc.live, tc.given, tc.planned, tc.overrides)); got != tc.want {
			t.Errorf("%s: got %s, want %s", name, got, tc.want)
		}
	}
}

func testAccOverridesTreeConfig(suffix int) string {
	var b strings.Builder
	b.WriteString(testAccProviderConfig())
	fmt.Fprintf(&b, "resource \"metabase_permission_group\" \"test\" {\n  name = \"tf_acc_ovr_%d\"\n}\n", suffix)
	for _, c := range overridesTree {
		fmt.Fprintf(&b, "resource \"metabase_collection\" %q {\n  name = \"tf_acc_ovr_%s_%d\"\n", c.name, c.name, suffix)
		if c.parent != "" {
			fmt.Fprintf(&b, "  parent_id = metabase_collection.%s.id\n", c.parent)
		}
		b.WriteString("}\n")
	}
	return b.String()
}

// overrides is the body of the map, e.g. `(metabase_collection.b.id) = "none"`.
func testAccOverridesConfig(suffix int, permission string, overrides string) string {
	return testAccOverridesTreeConfig(suffix) + fmt.Sprintf(`
resource "metabase_collection_permission" "test" {
  group_id      = metabase_permission_group.test.id
  collection_id = metabase_collection.top.id
  permission    = %q
  propagate     = true
  overrides = {
    %s
  }
  depends_on = [metabase_collection.a1, metabase_collection.b1, metabase_collection.b3]
}
`, permission, overrides)
}

// testAccCheckTree asserts the group's permission on every collection of the tree,
// in the order of overridesTree ("-" = no grant).
func testAccCheckTree(want ...string) resource.TestCheckFunc {
	var checks []resource.TestCheckFunc
	for i, c := range overridesTree {
		checks = append(checks, testAccCheckEdge("metabase_collection."+c.name, strings.TrimPrefix(want[i], "-")))
	}
	return resource.ComposeAggregateTestCheckFunc(checks...)
}

func TestAccCollectionPermissionOverrides(t *testing.T) {
	suffix := rand.Int()
	const res = "metabase_collection_permission.test"
	var groupId, topId, aId, bId, b2Id string
	ctx := context.Background()
	inPlace := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(res, plancheck.ResourceActionUpdate)}}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			repo := repositories.NewCollectionPermissionRepository(newTestMetabaseClient())
			for _, id := range []string{topId, aId, bId, b2Id} {
				if perm, found, err := repo.Get(ctx, groupId, id); err != nil || found {
					return fmt.Errorf("collection %s after destroy: (%q, %v)", id, perm, err)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				// Everything created at once (the ids are unknown at plan time), and an
				// override inside another one.
				Config: testAccOverridesConfig(suffix, "read", `(metabase_collection.b.id) = "none"
    (metabase_collection.b2.id) = "write"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					//               top     a       a1      b    b1   b2       b3
					testAccCheckTree("read", "read", "read", "-", "-", "write", "write"),
					resource.TestCheckResourceAttr(res, "overrides.%", "2"),
					func(s *terraform.State) error {
						id := func(name string) string { return s.RootModule().Resources[name].Primary.ID }
						groupId, topId = id("metabase_permission_group.test"), id("metabase_collection.top")
						aId, bId, b2Id = id("metabase_collection.a"), id("metabase_collection.b"), id("metabase_collection.b2")
						return nil
					},
				),
			},
			{
				ResourceName:            res,
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"propagate", "overrides"},
			},
			{
				// Metabase copies the parent's access: a new folder needs no change here.
				PreConfig: func() {
					client := newTestMetabaseClient()
					cols, repo := repositories.NewCollectionRepository(client), repositories.NewCollectionPermissionRepository(client)
					for parent, want := range map[string]string{aId: "read", bId: "", b2Id: "write"} {
						c, err := cols.Create(ctx, fmt.Sprintf("tf_acc_ovr_new_%d", suffix), &parent, nil)
						if err != nil {
							t.Fatal(err)
						}
						if perm, _, err := repo.Get(ctx, groupId, fmt.Sprint(c.Id)); err != nil || perm != want {
							t.Errorf("new folder in %s: got (%q, %v), want %q", parent, perm, err, want)
						}
					}
				},
				Config: testAccOverridesConfig(suffix, "read", `(metabase_collection.b.id) = "none"
    (metabase_collection.b2.id) = "write"`),
				PlanOnly: true,
			},
			{
				// Removing an override gives its folder what is above it.
				Config:           testAccOverridesConfig(suffix, "read", `(metabase_collection.b.id) = "none"`),
				ConfigPlanChecks: inPlace,
				Check:            testAccCheckTree("read", "read", "read", "-", "-", "-", "-"),
			},
			{
				// Changing the permission keeps the overrides.
				Config:           testAccOverridesConfig(suffix, "write", `(metabase_collection.b.id) = "none"`),
				ConfigPlanChecks: inPlace,
				Check:            testAccCheckTree("write", "write", "write", "-", "-", "-", "-"),
			},
			{
				// Opened by hand in the UI: drift, and the apply closes the whole branch again.
				PreConfig: func() {
					repo := repositories.NewCollectionPermissionRepository(newTestMetabaseClient())
					if err := repo.SetMany(ctx, groupId, []string{bId, b2Id}, "read"); err != nil {
						t.Fatal(err)
					}
				},
				Config:           testAccOverridesConfig(suffix, "write", `(metabase_collection.b.id) = "none"`),
				ConfigPlanChecks: inPlace,
				Check:            testAccCheckTree("write", "write", "write", "-", "-", "-", "-"),
			},
			{
				// An archived override: no drift (the graph hides it), and it keeps its own
				// permissions while the rest changes.
				PreConfig: func() {
					if err := repositories.NewCollectionRepository(newTestMetabaseClient()).Archive(ctx, bId); err != nil {
						t.Fatal(err)
					}
				},
				Config: testAccOverridesArchivedConfig(suffix, "write", `(metabase_collection.b.id) = "none"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(res, plancheck.ResourceActionNoop),
				}},
				Check: resource.TestCheckResourceAttr(res, "overrides.%", "1"),
			},
			{
				Config: testAccOverridesArchivedConfig(suffix, "read", `(metabase_collection.b.id) = "none"`),
				Check:  testAccCheckEdge("metabase_collection.a1", "read"),
			},
			{
				// Restored: still closed.
				Config: testAccOverridesConfig(suffix, "read", `(metabase_collection.b.id) = "none"`),
				Check:  testAccCheckTree("read", "read", "read", "-", "-", "-", "-"),
			},
			{
				// Without overrides the whole subtree gets the permission.
				Config: strings.Replace(testAccOverridesConfig(suffix, "read", ""), "overrides = {\n    \n  }", "", 1),
				Check: resource.ComposeAggregateTestCheckFunc(
					testAccCheckTree("read", "read", "read", "read", "read", "read", "read"),
					resource.TestCheckNoResourceAttr(res, "overrides.%"),
				),
			},
		},
	})
}

// testAccOverridesArchivedConfig is the same tree with b (and so b1, b2, b3) in the Trash.
func testAccOverridesArchivedConfig(suffix int, permission string, overrides string) string {
	config := testAccOverridesConfig(suffix, permission, overrides)
	for _, name := range []string{"b", "b1", "b2", "b3"} {
		header := fmt.Sprintf("resource \"metabase_collection\" %q {\n", name)
		config = strings.Replace(config, header, header+"  archived = true\n", 1)
	}
	return config
}

func TestAccCollectionPermissionOverrides_rejected(t *testing.T) {
	suffix := rand.Int()
	tree := testAccOverridesTreeConfig(suffix)
	grant := func(collection string, propagate bool, overrides string) string {
		return tree + fmt.Sprintf(`
resource "metabase_collection_permission" "test" {
  group_id      = metabase_permission_group.test.id
  collection_id = metabase_collection.%s.id
  permission    = "read"
  propagate     = %t
  overrides     = { %s }
}
`, collection, propagate, overrides)
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: tree},
			{Config: grant("top", false, `"5" = "none"`), PlanOnly: true, ExpectError: regexp.MustCompile("Overrides need propagate")},
			{Config: grant("top", true, `"5" = "deny"`), PlanOnly: true, ExpectError: regexp.MustCompile("must be one of")},
			{Config: grant("top", true, `"root" = "none"`), PlanOnly: true, ExpectError: regexp.MustCompile("Invalid collection id")},
			// Known ids: these fail in the plan, before anything is written.
			{Config: grant("top", true, `"999999" = "none"`), PlanOnly: true, ExpectError: regexp.MustCompile(`not a sub-collection`)},
			{Config: grant("a", true, `(metabase_collection.b.id) = "none"`), PlanOnly: true, ExpectError: regexp.MustCompile(`not a sub-collection`)},
			{Config: grant("a", true, `(metabase_collection.top.id) = "none"`), PlanOnly: true, ExpectError: regexp.MustCompile(`not a sub-collection`)},
			{Config: grant("a", true, `(metabase_collection.a.id) = "none"`), PlanOnly: true, ExpectError: regexp.MustCompile(`Override on the collection itself`)},
			{Config: tree + `
resource "metabase_collection_permission" "test" {
  group_id      = metabase_permission_group.test.id
  collection_id = "999998"
  permission    = "read"
  propagate     = true
  overrides     = { "999999" = "none" }
}
`, PlanOnly: true, ExpectError: regexp.MustCompile(`no longer exists`)},
			{Config: tree, PlanOnly: true}, // nothing was created by the steps above
		},
	})
}

// A folder that leaves the subtree in the UI must not break plans that do not
// touch the resource, and must be fixed by the next one that does.
func TestAccCollectionPermissionOverrides_movedAway(t *testing.T) {
	suffix := rand.Int()
	config := func(permission string) string {
		// parent_id is ignored: the folder is moved by hand.
		c := testAccOverridesConfig(suffix, permission, `(metabase_collection.b.id) = "write"`)
		return strings.Replace(c, "resource \"metabase_collection\" \"b\" {\n", "resource \"metabase_collection\" \"b\" {\n  lifecycle {\n    ignore_changes = [parent_id]\n  }\n", 1)
	}
	var groupId, bId string

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: config("read"),
				Check: func(s *terraform.State) error {
					bId = s.RootModule().Resources["metabase_collection.b"].Primary.ID
					groupId = s.RootModule().Resources["metabase_permission_group.test"].Primary.ID
					return nil
				},
			},
			{
				PreConfig: func() {
					name := fmt.Sprintf("tf_acc_ovr_b_%d", suffix)
					if _, err := repositories.NewCollectionRepository(newTestMetabaseClient()).Update(context.Background(), bId, &name, nil, nil); err != nil {
						t.Fatal(err)
					}
				},
				Config:   config("read"),
				PlanOnly: true,
			},
			{
				// Not this resource's any more: another permission there is not drift.
				PreConfig: func() {
					repo := repositories.NewCollectionPermissionRepository(newTestMetabaseClient())
					if err := repo.Set(context.Background(), groupId, bId, "read"); err != nil {
						t.Fatal(err)
					}
				},
				Config:   config("read"),
				PlanOnly: true,
			},
			{Config: config("write"), ExpectError: regexp.MustCompile(`not a sub-collection`)},
			{Config: config("read"), PlanOnly: true}, // the failed plan wrote nothing
			{
				// Dropping the override works, and does not touch the folder.
				Config: strings.Replace(config("write"), `(metabase_collection.b.id) = "write"`, "", 1),
				Check: func(*terraform.State) error {
					got, _, err := repositories.NewCollectionPermissionRepository(newTestMetabaseClient()).Get(context.Background(), groupId, bId)
					if err == nil && got != "read" {
						err = fmt.Errorf("got %q on the folder moved away, want read", got)
					}
					return err
				},
			},
		},
	})
}

// An archived override with access: the graph hides it, which must not look like drift.
func TestAccCollectionPermissionOverrides_archivedWithAccess(t *testing.T) {
	suffix := rand.Int()
	const override = `(metabase_collection.b.id) = "write"`
	var bId string

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: testAccOverridesConfig(suffix, "read", override),
				Check: func(s *terraform.State) error {
					bId = s.RootModule().Resources["metabase_collection.b"].Primary.ID
					return nil
				},
			},
			{
				PreConfig: func() {
					if err := repositories.NewCollectionRepository(newTestMetabaseClient()).Archive(context.Background(), bId); err != nil {
						t.Fatal(err)
					}
				},
				Config: testAccOverridesArchivedConfig(suffix, "read", override),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("metabase_collection_permission.test", plancheck.ResourceActionNoop),
				}},
			},
			{
				Config: testAccOverridesConfig(suffix, "read", override), // restored
				Check:  testAccCheckTree("read", "read", "read", "write", "write", "write", "write"),
			},
		},
	})
}

// A private folder added to a shared one together with its sub-folders, which the
// permission does not depend on: they must not keep the access copied from it.
func TestAccCollectionPermissionOverrides_newPrivateFolder(t *testing.T) {
	suffix := rand.Int()
	base := testAccProviderConfig() + fmt.Sprintf(`
resource "metabase_permission_group" "test" {
  name = "tf_acc_ovr_new_%[1]d"
}
resource "metabase_collection" "top" {
  name = "tf_acc_ovr_new_top_%[1]d"
}
`, suffix)
	permission := func(overrides string) string {
		return `
resource "metabase_collection_permission" "test" {
  group_id      = metabase_permission_group.test.id
  collection_id = metabase_collection.top.id
  permission    = "read"
  propagate     = true
  ` + overrides + `
}
`
	}
	private := fmt.Sprintf(`
resource "metabase_collection" "private" {
  name      = "tf_acc_ovr_new_private_%[1]d"
  parent_id = metabase_collection.top.id
}
resource "metabase_collection" "inside" {
  count     = 8
  name      = "tf_acc_ovr_new_inside_%[1]d_${count.index}"
  parent_id = metabase_collection.private.id
}
`, suffix)
	checks := []resource.TestCheckFunc{testAccCheckEdge("metabase_collection.top", "read"), testAccCheckEdge("metabase_collection.private", "")}
	for i := range 8 {
		checks = append(checks, testAccCheckEdge(fmt.Sprintf("metabase_collection.inside.%d", i), ""))
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: base + permission("")},
			{
				Config: base + private + permission(`overrides = { (metabase_collection.private.id) = "none" }`),
				Check:  resource.ComposeAggregateTestCheckFunc(checks...),
			},
		},
	})
}

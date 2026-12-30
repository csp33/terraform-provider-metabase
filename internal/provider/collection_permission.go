// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/csp33/terraform-provider-metabase/sdk/metabase"
	"github.com/csp33/terraform-provider-metabase/sdk/metabase/models/terraform"
	"github.com/csp33/terraform-provider-metabase/sdk/metabase/repositories"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// Propagation & edge-case semantics (mirrors the UI "Also change sub-collections"):
//   - propagate=true: create/update write the SAME permission on the collection
//     and every current descendant in ONE graph PUT; delete revokes the whole
//     subtree. Only the ROOT edge is tracked in state — descendants are a
//     side effect, so sub-collections stay UI-manageable without drift, and a
//     descendant created later inherits the parent's perms natively anyway.
//   - propagate true->false never revokes previously propagated edges (the
//     provider doesn't own them); delete the resource to revoke.
//   - personal collections: never touched (filtered out of the expansion).
//   - archived (trashed) collections: SKIPPED on create/update (restore must
//     recover a collection's own permissions untouched; Metabase hides them
//     from the graph but silently accepts writes) and INCLUDED on delete (no
//     access may survive in the Trash after a revoke). An archived ROOT
//     freezes the resource (clean plan) instead of looping create/apply, and
//     creating/updating onto an archived root fails loudly.
//   - hard-deleted (Trash emptied) ROOT: Read drops it from state and Create
//     fails with an explicit error. This resource only manages the edge and
//     never creates collections — the operator either recreates the collection
//     (metabase_collection can manage them) or removes the grant.
//   - collection_id "root" (the virtual "Our Analytics" root): propagation
//     expands to EVERY non-personal collection, and any collection created
//     afterwards copies the permissions of its parent — the natural shape for
//     groups that see/curate everything. Root cannot be archived or deleted, so
//     the existence/archived checks are skipped.
//
// Overrides (only with propagate=true) are the parts of the subtree with another
// permission. Everything is written in the same graph PUT, so no existing folder
// gets the propagated permission first and its override later:
//   - each folder gets the permission of the nearest override above it (itself
//     included), or else the propagated one. An override therefore covers what
//     hangs from it, and may hold another override further down.
//   - unlike the rest of the subtree, overrides ARE tracked in state: a change
//     made by hand on one of those folders is drift.
//   - an override must be a sub-collection of collection_id. Checked at plan
//     time, only for resources that change, and again before writing.
//   - an update warns at plan time about the folders it changes although the
//     configuration does not name them (moved in, restored, changed by hand), and
//     about removed overrides whose access it cannot change (moved out, archived).
//   - an archived override is skipped, with a warning, like any other archived
//     sub-collection.
func NewCollectionPermission() resource.Resource {
	collectionPermission := &CollectionPermission{}

	baseResource := &BaseResource{
		TypeName: "collection_permission",
		ConfigureRepository: func(client *metabase.MetabaseAPIClient) {
			collectionPermission.configured = client.Host != "" && client.APIKey != ""
			collectionPermission.repository = repositories.NewCollectionPermissionRepository(client)
			collectionPermission.collections = repositories.NewCollectionRepository(client)
		},
		GetSchema: func(ctx context.Context) schema.Schema {
			return schema.Schema{
				MarkdownDescription: "Permission of one permission group on one collection (an edge of the Metabase collection graph). Removing the resource revokes access (sets it to \"none\").\n\n" +
					"With `propagate = true` the permission is also applied to every descendant sub-collection in a single graph update, like the UI's \"Also change sub-collections\" toggle (Metabase does not compute inheritance — a sub-collection only copies its parent's permissions when it is created). Only this edge is tracked in state: descendants are a side effect, so they never drift, and collections moved in or out of the subtree later are not re-reconciled: a moved collection keeps its own permissions until the next update of this resource, which writes the whole subtree again. The plan of that update warns about the sub-collections that change although the configuration does not name them.\n\n" +
					"`overrides` are the parts of that subtree with another permission, for example a private folder inside a shared one. Each folder gets the permission of the nearest override above it (itself included), or else `permission`. The collections named in `overrides` are tracked in state, unlike the rest of the subtree: a permission changed by hand on a collection below one of them is not detected. A collection moved into a `\"none\"` override also keeps its permissions until the next update: if a `metabase_collection` is moved in the same apply, add it to `depends_on`, so that it is moved first. Removing an override gives the collection back the permission above it, unless it is no longer inside `collection_id` or it is archived: then its access stays as it is, and has to be revoked in Metabase or managed with its own resource (the plan warns about it). Destroying the resource does not revoke the access of one that is no longer inside either. In a module, use `null` and not `{}` as the default: going from none to `{}` is an update, which writes the whole subtree again.\n\n" +
					"Never use two of these resources for the same group on a collection and on another one below it: they would overwrite each other. To turn the lower one into an override, or to drop it because the upper one now covers it, remove it from the state without destroying it (a `removed` block with `destroy = false`, or `terraform state rm`): destroying it could revoke what the upper one has just granted. If the upper one does not change in the same apply, the lower collection keeps the permission it had: re-apply the upper one with `-replace`. For the same reason, do not destroy the upper one and create the lower one in the same apply: use two.\n\n" +
					"Edge cases: personal collections are never touched. Archived (trashed) collections are skipped on create/update — restoring one recovers its own permissions untouched — and included on delete, so no access survives in the Trash; if the target collection itself is archived the resource freezes (clean plan) and creating onto it fails explicitly. If the collection was permanently deleted (Trash emptied), recreate it (e.g. with `metabase_collection`) or remove the grant.\n\n" +
					"A grant on `collection_id = \"root\"` (the virtual \"Our Analytics\" collection) with `propagate = true` expands to EVERY non-personal collection, and a collection created afterwards copies the permissions of its parent (root for a top-level one) — the natural shape for groups that must see or curate everything. Note that write access on root is also what allows creating new top-level collections.",
				Attributes: map[string]schema.Attribute{
					"id": schema.StringAttribute{
						Computed:            true,
						MarkdownDescription: "Composite id \"<group_id>:<collection_id>\"",
						PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
					},
					"group_id": schema.StringAttribute{
						MarkdownDescription: "ID of the permission group",
						Required:            true,
						PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
					},
					"collection_id": schema.StringAttribute{
						MarkdownDescription: "ID of the collection, or `\"root\"` for the virtual root collection (\"Our Analytics\").",
						Required:            true,
						PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
					},
					"permission": schema.StringAttribute{
						MarkdownDescription: "Access level: \"read\" or \"write\" (to revoke, delete the resource; there is no \"none\" value).",
						Required:            true,
						Validators:          []validator.String{OneOfValidator("read", "write")},
					},
					"propagate": schema.BoolAttribute{
						MarkdownDescription: "Also apply the permission to every descendant sub-collection (and revoke the whole subtree on delete). Only this edge is tracked in state: descendants never drift, and collections moved in/out of the subtree later are not re-reconciled until the next update. Archived descendants are skipped except on delete; personal collections are never touched. Setting it back to false does NOT revoke already-propagated edges, overrides included.",
						Optional:            true,
						Computed:            true,
						Default:             booldefault.StaticBool(false),
					},
					"overrides": schema.MapAttribute{
						MarkdownDescription: "Sub-collections with another permission than the propagated one: a map of collection id => `\"none\"`, `\"read\"` or `\"write\"`. Requires `propagate = true`. Each override also covers everything below it, unless a deeper override says otherwise. Everything is written in a single graph update, and overrides are tracked in state. Every id must be a sub-collection of `collection_id`: this is checked at plan time when the resource changes, so if the same change moves a collection into the subtree, apply the move first.",
						Optional:            true,
						ElementType:         types.StringType,
						Validators:          []validator.Map{collectionOverridesValidator{}},
					},
				},
			}
		},
		CreateFunc: func(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
			var plan terraform.CollectionPermissionTerraformModel
			resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
			if resp.Diagnostics.HasError() {
				return
			}

			if err := collectionPermission.apply(ctx, plan); err != nil {
				resp.Diagnostics.AddError("Create Error", err.Error())
				return
			}

			plan.Id = idOf(plan.GroupId.ValueString(), plan.CollectionId.ValueString())
			resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		},
		ReadFunc: func(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
			var state terraform.CollectionPermissionTerraformModel
			resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
			if resp.Diagnostics.HasError() {
				return
			}

			groupId, collectionId, err := splitEdgeID(state.Id.ValueString())
			if err != nil {
				resp.Diagnostics.AddError("Read Error", err.Error())
				return
			}

			permission, found, err := collectionPermission.repository.Get(ctx, groupId, collectionId)
			if err != nil {
				resp.Diagnostics.AddError("Get Error", fmt.Sprintf("Unable to get collection permission: %s", err))
				return
			}
			if !found {
				if collectionId == "root" { // root always exists and never archives
					resp.State.RemoveResource(ctx)
					return
				}
				// Absent from the graph: revoked out-of-band, archived or gone.
				col, cerr := collectionPermission.collections.Get(ctx, collectionId)
				var notFound *metabase.NotFoundError
				switch {
				case errors.As(cerr, &notFound):
					resp.State.RemoveResource(ctx) // hard-deleted: dead grant
				case cerr != nil:
					resp.Diagnostics.AddError("Get Error", fmt.Sprintf("Unable to check collection %s: %s", collectionId, cerr))
				case col.Archived:
					// Trashed: perms persist but are hidden — freeze (keep state).
				default:
					resp.State.RemoveResource(ctx) // edge truly revoked
				}
				return
			}

			result := terraform.CollectionPermissionTerraformModel{
				Id:           idOf(groupId, collectionId),
				GroupId:      stringValue(groupId),
				CollectionId: stringValue(collectionId),
				Permission:   stringValue(permission),
				Propagate:    types.BoolValue(state.Propagate.ValueBool()),
			}
			var outside []string
			result.Overrides, outside, err = collectionPermission.readOverrides(ctx, groupId, collectionId, state.Overrides)
			if err != nil {
				resp.Diagnostics.AddError("Get Error", fmt.Sprintf("Unable to get the overrides of collection %s: %s", collectionId, err))
				return
			}
			if len(outside) > 0 {
				resp.Diagnostics.AddAttributeWarning(path.Root("overrides"), "Overrides outside the collection",
					fmt.Sprintf("Group %s no longer has the permission these overrides of collection %s say, and they are not sub-collections of it any more (moved out of it or permanently deleted): %s. %s",
						groupId, collectionId, strings.Join(outside, ", "), leftoverAccess))
			}
			resp.Diagnostics.Append(resp.State.Set(ctx, &result)...)
		},
		UpdateFunc: func(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
			var plan terraform.CollectionPermissionTerraformModel
			resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
			if resp.Diagnostics.HasError() {
				return
			}

			if err := collectionPermission.apply(ctx, plan); err != nil {
				resp.Diagnostics.AddError("Update Error", err.Error())
				return
			}

			resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		},
		DeleteFunc: func(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
			var state terraform.CollectionPermissionTerraformModel
			resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
			if resp.Diagnostics.HasError() {
				return
			}
			collectionId := state.CollectionId.ValueString()

			if collectionId != "root" { // root always exists
				_, err := collectionPermission.collections.Get(ctx, collectionId)
				var notFound *metabase.NotFoundError
				if errors.As(err, &notFound) {
					return // hard-deleted: its permission rows are gone with it
				}
			}

			err := repositories.WithStableTree(func() error {
				return collectionPermission.repository.SetEdgesOf(ctx, state.GroupId.ValueString(), func() (map[string]string, error) {
					edges := map[string]string{collectionId: "none"}
					if state.Propagate.ValueBool() {
						// Include archived descendants: no access may survive in the Trash.
						descendants, err := collectionPermission.repository.Descendants(ctx, collectionId, true)
						if err != nil {
							return nil, fmt.Errorf("unable to list sub-collections of %s: %w", collectionId, err)
						}
						for _, d := range descendants {
							edges[d.Id] = "none"
						}
					}
					return edges, nil
				})
			})
			if err != nil {
				resp.Diagnostics.AddError("Delete Error", fmt.Sprintf("Unable to revoke collection permission: %s", err))
			}
		},
	}

	collectionPermission.BaseResource = baseResource

	return collectionPermission
}

// ValidateConfig rejects overrides that can never work, before any request.
func (c *CollectionPermission) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config terraform.CollectionPermissionTerraformModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() || len(config.Overrides.Elements()) == 0 {
		return
	}
	if !config.Propagate.IsUnknown() && !config.Propagate.ValueBool() {
		resp.Diagnostics.AddAttributeError(path.Root("overrides"), "Overrides need propagate",
			"overrides are exceptions to a propagated permission: set propagate = true, or remove them.")
	}
	if _, ok := config.Overrides.Elements()[config.CollectionId.ValueString()]; ok {
		resp.Diagnostics.AddAttributeError(path.Root("overrides"), "Override on the collection itself",
			fmt.Sprintf("Collection %s is the target of this resource: its access is `permission`.", config.CollectionId.ValueString()))
	}
}

// ModifyPlan checks the overrides against the collection tree, so that a wrong id
// fails the plan and not the apply, and warns about what else an update changes.
// Only for a resource that is about to change:
// a folder moved or deleted in the UI must not break unrelated plans.
func (c *CollectionPermission) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || req.Plan.Raw.Equal(req.State.Raw) || !c.configured {
		return // destroy, no change, or the provider's host or key are not known until apply
	}
	var plan terraform.CollectionPermissionTerraformModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	var state *terraform.CollectionPermissionTerraformModel // nil on create
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || plan.CollectionId.IsUnknown() || !plan.Propagate.ValueBool() {
		return // only one folder, or not known until apply
	}
	update := state != nil && state.Propagate.ValueBool() &&
		state.GroupId.Equal(plan.GroupId) && state.CollectionId.Equal(plan.CollectionId) &&
		!plan.Permission.IsUnknown() && !plan.Overrides.IsUnknown() &&
		len(stringMap(plan.Overrides)) == len(plan.Overrides.Elements())
	if !update && len(plan.Overrides.Elements()) == 0 {
		return
	}

	descendants, err := c.repository.Descendants(ctx, plan.CollectionId.ValueString(), true)
	if err != nil {
		resp.Diagnostics.AddError("Plan Error", fmt.Sprintf("Unable to list sub-collections of %s: %s", plan.CollectionId.ValueString(), err))
		return
	}
	if update {
		c.warnUnnamedChanges(ctx, *state, plan, descendants, resp)
		c.warnLeftovers(ctx, *state, plan, descendants, resp)
	}
	archived, err := checkOverrides(plan.CollectionId.ValueString(), slices.Sorted(maps.Keys(plan.Overrides.Elements())), descendants)
	if err != nil {
		collectionId := plan.CollectionId.ValueString()
		var notFound *metabase.NotFoundError
		if collectionId != "root" {
			if _, cerr := c.collections.Get(ctx, collectionId); errors.As(cerr, &notFound) {
				resp.Diagnostics.AddAttributeError(path.Root("collection_id"), "Collection not found", missingCollection(collectionId))
				return
			}
		}
		resp.Diagnostics.AddAttributeError(path.Root("overrides"), "Wrong overrides", err.Error())
		return
	}
	if len(archived) > 0 {
		resp.Diagnostics.AddAttributeWarning(path.Root("overrides"), "Archived collections in overrides",
			fmt.Sprintf("Archived collections keep their own permissions, so these overrides of collection %s are not applied: %s. Re-apply after restoring the collections. %s",
				plan.CollectionId.ValueString(), strings.Join(archived, ", "), leftoverAccess))
	}
}

// maxListed bounds how many folders a warning names.
const maxListed = 20

// warnUnnamedChanges tells which folders an update changes although nothing in the
// configuration does. The plan has no other sign of it.
func (c *CollectionPermission) warnUnnamedChanges(ctx context.Context, state, plan terraform.CollectionPermissionTerraformModel, descendants []repositories.Descendant, resp *resource.ModifyPlanResponse) {
	groupId, overrides := plan.GroupId.ValueString(), stringMap(plan.Overrides)
	live := make(map[string]string, len(descendants))
	for _, d := range descendants {
		permission, found, err := c.repository.Get(ctx, groupId, d.Id)
		if err != nil {
			resp.Diagnostics.AddError("Plan Error", fmt.Sprintf("Unable to get the permissions of group %s: %s", groupId, err))
			return
		}
		if !found {
			permission = "none"
		}
		live[d.Id] = permission
	}
	changes := unnamedChanges(descendants, live,
		repositories.PropagatedEdges(descendants, state.Permission.ValueString(), stringMap(state.Overrides)),
		repositories.PropagatedEdges(descendants, plan.Permission.ValueString(), overrides), overrides)
	if len(changes) == 0 {
		return
	}
	list := strings.Join(changes[:min(len(changes), maxListed)], ", ")
	if len(changes) > maxListed {
		list += fmt.Sprintf(" and %d more", len(changes)-maxListed)
	}
	resp.Diagnostics.AddWarning("Other sub-collections change too",
		fmt.Sprintf("This update of group %s on collection %s writes its whole subtree, and some sub-collections have a permission it did not give them (moved in, restored, or changed by hand). They change too, with what they hold: %s. To give one of them another permission, add it to overrides.",
			groupId, plan.CollectionId.ValueString(), list))
}

// warnLeftovers tells which overrides an update drops without changing the access of
// their folder, because the resource does not write it any more.
func (c *CollectionPermission) warnLeftovers(ctx context.Context, state, plan terraform.CollectionPermissionTerraformModel, descendants []repositories.Descendant, resp *resource.ModifyPlanResponse) {
	groupId, kept := plan.GroupId.ValueString(), stringMap(plan.Overrides)
	var left []string
	for id, permission := range stringMap(state.Overrides) {
		i := slices.IndexFunc(descendants, func(d repositories.Descendant) bool { return d.Id == id })
		if _, ok := kept[id]; ok || (i >= 0 && !descendants[i].Archived) {
			continue
		}
		if i < 0 { // moved out: what it has now. The graph hides an archived one.
			live, found, err := c.repository.Get(ctx, groupId, id)
			if err != nil {
				resp.Diagnostics.AddError("Plan Error", fmt.Sprintf("Unable to get the permissions of group %s: %s", groupId, err))
				return
			}
			if !found {
				continue
			}
			permission = live
		}
		if permission != "none" {
			left = append(left, fmt.Sprintf("%s (%s)", id, permission))
		}
	}
	if len(left) == 0 {
		return
	}
	slices.Sort(left)
	resp.Diagnostics.AddAttributeWarning(path.Root("overrides"), "Access left on removed overrides",
		fmt.Sprintf("Group %s keeps its access on these overrides removed from collection %s, because they were moved out of it or are archived: %s. %s",
			groupId, plan.CollectionId.ValueString(), strings.Join(left, ", "), leftoverAccess))
}

// unnamedChanges returns the folders with a permission that is neither the one the
// resource gave them nor the planned one, as "id (now -> planned)". Without those
// named in overrides, which the plan shows, and those inside one with the same change.
func unnamedChanges(descendants []repositories.Descendant, live, given, planned, overrides map[string]string) []string {
	change := map[string]string{}
	for _, d := range descendants {
		if _, named := overrides[d.Id]; !named && !d.Archived && live[d.Id] != given[d.Id] && live[d.Id] != planned[d.Id] {
			change[d.Id] = live[d.Id] + " -> " + planned[d.Id]
		}
	}
	var out []string
	for _, d := range descendants {
		own, changes := change[d.Id]
		if !changes || (len(d.Ancestors) > 0 && change[d.Ancestors[len(d.Ancestors)-1]] == own) {
			continue
		}
		out = append(out, fmt.Sprintf("%s (%s)", d.Id, own))
	}
	return out
}

// stringMap returns the known values of a map of strings.
func stringMap(m types.Map) map[string]string {
	out := make(map[string]string, len(m.Elements()))
	for k, v := range m.Elements() {
		if s, ok := v.(types.String); ok && !s.IsNull() && !s.IsUnknown() {
			out[k] = s.ValueString()
		}
	}
	return out
}

// checkOverrides returns the ids that are archived, and an error if any is not a
// sub-collection of collectionId.
func checkOverrides(collectionId string, ids []string, descendants []repositories.Descendant) (archived []string, err error) {
	isArchived := make(map[string]bool, len(descendants))
	for _, d := range descendants {
		isArchived[d.Id] = d.Archived
	}
	var outside []string
	for _, id := range ids {
		if a, ok := isArchived[id]; !ok {
			outside = append(outside, id)
		} else if a {
			archived = append(archived, id)
		}
	}
	if len(outside) > 0 {
		return nil, fmt.Errorf("not a sub-collection of %s (moved out of it, permanently deleted, personal, or a wrong id): %s. Fix or remove these overrides. %s", collectionId, strings.Join(outside, ", "), leftoverAccess)
	}
	return archived, nil
}

func missingCollection(id string) string {
	return fmt.Sprintf("collection %s no longer exists (permanently deleted?) — recreate it (e.g. with metabase_collection) or remove this grant", id)
}

// leftoverAccess is what to know before removing an override of a collection that
// the resource cannot write any more.
const leftoverAccess = "Removing an override does not change the access the group has on that collection: if it should not keep it, revoke it in Metabase or manage it with its own resource."

// readOverrides returns the overrides with the permission each folder has now.
// Those that are not active sub-collections keep the declared value: an archived
// one is hidden from the graph, and one moved or deleted is not this resource's.
// The latter are also returned in outside, if their permission is another one.
func (c *CollectionPermission) readOverrides(ctx context.Context, groupId string, collectionId string, declared types.Map) (current types.Map, outside []string, err error) {
	if len(declared.Elements()) == 0 {
		return declared, nil, nil
	}
	live := make(map[string]attr.Value, len(declared.Elements()))
	var differ []string
	for id, value := range declared.Elements() {
		live[id] = value
		permission, found, err := c.repository.Get(ctx, groupId, id)
		if err != nil {
			return declared, nil, err
		}
		if !found {
			permission = "none"
		}
		if !value.Equal(stringValue(permission)) {
			live[id] = stringValue(permission)
			differ = append(differ, id)
		}
	}
	if len(differ) == 0 {
		return declared, nil, nil
	}

	descendants, err := c.repository.Descendants(ctx, collectionId, true)
	if err != nil {
		return declared, nil, err
	}
	for _, id := range differ {
		i := slices.IndexFunc(descendants, func(d repositories.Descendant) bool { return d.Id == id })
		if i < 0 {
			outside = append(outside, id)
		}
		if i < 0 || descendants[i].Archived {
			live[id] = declared.Elements()[id]
		}
	}
	slices.Sort(outside)
	return types.MapValueMust(types.StringType, live), outside, nil
}

// apply validates the target collection and sets the permission, expanding to
// active descendants when propagate is on (shared by Create and Update).
func (c *CollectionPermission) apply(ctx context.Context, plan terraform.CollectionPermissionTerraformModel) error {
	collectionId := plan.CollectionId.ValueString()

	if collectionId != "root" { // root always exists and never archives
		col, err := c.collections.Get(ctx, collectionId)
		var notFound *metabase.NotFoundError
		if errors.As(err, &notFound) {
			return errors.New(missingCollection(collectionId))
		}
		if err != nil {
			return fmt.Errorf("unable to check collection %s: %s", collectionId, err)
		}
		if col.Archived {
			return fmt.Errorf("collection %s is archived — restore it or remove this grant (Metabase would accept the write silently without showing it)", collectionId)
		}
	}

	overrides := map[string]string{}
	for id, value := range plan.Overrides.Elements() {
		permission, ok := value.(types.String)
		if !ok || permission.IsNull() || permission.IsUnknown() {
			return fmt.Errorf("the override of collection %s has no value", id)
		}
		overrides[id] = permission.ValueString()
	}

	return repositories.WithStableTree(func() error {
		return c.write(ctx, plan, overrides)
	})
}

// write sets the permission of the target and, with propagate, of its subtree.
func (c *CollectionPermission) write(ctx context.Context, plan terraform.CollectionPermissionTerraformModel, overrides map[string]string) error {
	collectionId := plan.CollectionId.ValueString()
	if !plan.Propagate.ValueBool() && len(overrides) > 0 { // propagate was unknown when the configuration was validated
		return errors.New("overrides need propagate = true")
	}

	err := c.repository.SetEdgesOf(ctx, plan.GroupId.ValueString(), func() (map[string]string, error) {
		edges := map[string]string{}
		if plan.Propagate.ValueBool() {
			descendants, err := c.repository.Descendants(ctx, collectionId, len(overrides) > 0)
			if err != nil {
				return nil, fmt.Errorf("unable to list sub-collections of %s: %s", collectionId, err)
			}
			if _, err := checkOverrides(collectionId, slices.Sorted(maps.Keys(overrides)), descendants); err != nil {
				return nil, err
			}
			edges = repositories.PropagatedEdges(descendants, plan.Permission.ValueString(), overrides)
		}
		edges[collectionId] = plan.Permission.ValueString()
		return edges, nil
	})
	if err != nil {
		return fmt.Errorf("unable to set collection permission: %s", err)
	}
	return nil
}

var _ resource.ResourceWithValidateConfig = &CollectionPermission{}
var _ resource.ResourceWithModifyPlan = &CollectionPermission{}

// CollectionPermission defines the resource implementation.
type CollectionPermission struct {
	*BaseResource
	repository  *repositories.CollectionPermissionRepository
	collections *repositories.CollectionRepository
	configured  bool // false while host or api_key are unknown (they come from another resource)
}

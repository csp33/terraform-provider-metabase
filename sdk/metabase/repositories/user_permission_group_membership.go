// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package repositories

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/csp33/terraform-provider-metabase/sdk/metabase"
	"github.com/csp33/terraform-provider-metabase/sdk/metabase/models/dtos"
)

type UserPermissionGroupMembershipRepository struct {
	client *metabase.MetabaseAPIClient
	// all holds every membership. Metabase has no endpoint for one of them.
	all *metabase.Snapshot[*membershipIndex]
}

// membershipIndex is the full list of memberships, by id and by user and group.
type membershipIndex struct {
	byId   map[string]*dtos.UserPermissionGroupMembershipDTO
	byPair map[string]*dtos.UserPermissionGroupMembershipDTO
}

func membershipPair(userId, groupId string) string { return userId + ":" + groupId }

func NewUserPermissionGroupMembershipRepository(client *metabase.MetabaseAPIClient) *UserPermissionGroupMembershipRepository {
	return &UserPermissionGroupMembershipRepository{
		client: client,
		all:    metabase.SharedSnapshot[*membershipIndex](client, "memberships"),
	}
}

func (r *UserPermissionGroupMembershipRepository) list(ctx context.Context) (*membershipIndex, error) {
	resp, err := r.client.Get(ctx, "/api/permissions/membership")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var res map[string][]*dtos.UserPermissionGroupMembershipDTO
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return nil, fmt.Errorf("failed to decode membership list: %w", err)
	}

	index := &membershipIndex{
		byId:   map[string]*dtos.UserPermissionGroupMembershipDTO{},
		byPair: map[string]*dtos.UserPermissionGroupMembershipDTO{},
	}
	for _, memberships := range res {
		for _, m := range memberships {
			index.byId[strconv.Itoa(m.MembershipId)] = m
			index.byPair[membershipPair(strconv.Itoa(m.UserId), strconv.Itoa(m.GroupId))] = m
		}
	}
	return index, nil
}

// find returns the membership of a user in a group, or nil. The shared list is
// enough to say "no" (Metabase rejects a duplicate anyway); a "yes" is confirmed with
// a fresh list, since this same run may have removed that membership, for example by
// replacing its group.
func (r *UserPermissionGroupMembershipRepository) find(ctx context.Context, userId string, groupId string) (*dtos.UserPermissionGroupMembershipDTO, error) {
	pair := membershipPair(userId, groupId)
	index, err := r.all.Get(ctx, 0, r.list)
	if err != nil || index.byPair[pair] == nil {
		return nil, err
	}
	if index, err = r.list(ctx); err != nil {
		return nil, err
	}
	return index.byPair[pair], nil
}

// alreadyMemberError is an import hint.
func alreadyMemberError(m *dtos.UserPermissionGroupMembershipDTO) error {
	return fmt.Errorf(
		"user %d is already a member of group %d (membership id %d); Terraform will not adopt it. Import it instead: `terraform import metabase_user_permission_group_membership.<name> %d`",
		m.UserId, m.GroupId, m.MembershipId, m.MembershipId,
	)
}

func (r *UserPermissionGroupMembershipRepository) Create(ctx context.Context, userId string, groupId string) (*dtos.UserPermissionGroupMembershipDTO, error) {
	// A duplicate (user, group) membership 500s; pre-check and return an import hint.
	// Creating does not invalidate the shared list: one read serves a whole apply.
	existing, err := r.find(ctx, userId, groupId)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return nil, alreadyMemberError(existing)
	}

	body := map[string]string{"group_id": groupId, "user_id": userId}
	resp, err := r.client.Post(ctx, "/api/permissions/membership", body)
	if err != nil {
		// Added by someone else after the shared list was read: same hint.
		r.all.Invalidate()
		if existing, findErr := r.find(ctx, userId, groupId); findErr == nil && existing != nil {
			return nil, alreadyMemberError(existing)
		}
		return nil, err
	}
	defer resp.Body.Close()

	var res []dtos.UserPermissionGroupMembershipDTO
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return nil, fmt.Errorf("failed to decode create response: %w", err)
	}

	for _, m := range res {
		if strconv.Itoa(m.UserId) == userId && strconv.Itoa(m.GroupId) == groupId {
			return &m, nil
		}
	}

	return nil, metabase.NewNotFoundError(fmt.Sprintf("Membership not found for user_id %s and group_id %s", userId, groupId))
}

// Get returns a membership from the shared list, or from a fresh one when it is
// not there (it may have been created after the list was read).
func (r *UserPermissionGroupMembershipRepository) Get(ctx context.Context, id string) (*dtos.UserPermissionGroupMembershipDTO, error) {
	asked := time.Now()
	index, err := r.all.Get(ctx, 0, r.list)
	if err != nil {
		return nil, err
	}
	if m, ok := index.byId[id]; ok {
		return m, nil
	}

	// Only one read since this call will do. Those missing at the same time (e.g.
	// their group was deleted) share it.
	if index, err = r.all.Get(ctx, time.Since(asked)+1, r.list); err != nil {
		return nil, err
	}
	if m, ok := index.byId[id]; ok {
		return m, nil
	}
	return nil, metabase.NewNotFoundError(fmt.Sprintf("Membership with ID %s not found", id))
}

func (r *UserPermissionGroupMembershipRepository) Delete(ctx context.Context, id string) error {
	defer r.all.Invalidate()
	path := fmt.Sprintf("/api/permissions/membership/%s", id)
	resp, err := r.client.Delete(ctx, path)
	if err != nil {
		// Idempotent: a membership already gone (e.g. group deleted) is a success.
		var notFound *metabase.NotFoundError
		if errors.As(err, &notFound) {
			return nil
		}
		return err
	}
	defer resp.Body.Close()

	return nil
}

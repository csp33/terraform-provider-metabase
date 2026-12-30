// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package repositories

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/csp33/terraform-provider-metabase/sdk/metabase"
	"github.com/csp33/terraform-provider-metabase/sdk/metabase/models/dtos"
)

// usersPageSize bounds each request for the list of users. Asked for all at once,
// Metabase fails above 65,535 (one query parameter per user).
const usersPageSize = 1000

type UserRepository struct {
	client *metabase.MetabaseAPIClient
	// all holds every user (active or not) by id.
	all *metabase.Snapshot[map[string]*dtos.UserDTO]
}

func NewUserRepository(client *metabase.MetabaseAPIClient) *UserRepository {
	return &UserRepository{
		client: client,
		all:    metabase.SharedSnapshot[map[string]*dtos.UserDTO](client, "users"),
	}
}

func (r *UserRepository) Create(ctx context.Context, email string, firstName string, lastName string) (*dtos.UserDTO, error) {
	defer r.all.Invalidate()
	body := map[string]string{"email": email, "first_name": firstName, "last_name": lastName}

	resp, err := r.client.Post(ctx, "/api/user", body)
	if err != nil {
		// Existing email (users are soft-deleted, so it stays reserved) returns 400;
		// return an import hint instead of adopting the account.
		var badRequest *metabase.BadRequestError
		if errors.As(err, &badRequest) && strings.Contains(strings.ToLower(badRequest.Message), "already in use") {
			return nil, r.emailInUseError(ctx, email)
		}
		return nil, err
	}
	defer resp.Body.Close()

	var res dtos.UserDTO
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return nil, fmt.Errorf("failed to decode create response: %w", err)
	}
	return &res, nil
}

// emailInUseError returns an import hint for an already-used email; never mutates the user.
func (r *UserRepository) emailInUseError(ctx context.Context, email string) error {
	existing, err := r.FindByEmail(ctx, email)
	if err == nil && existing != nil {
		return fmt.Errorf(
			"a user with email %q already exists (id %d, is_active=%t); Terraform will not adopt it. Import it instead: `terraform import metabase_user.<name> %d` (to reactivate a deactivated user, import it and set is_active = true)",
			email, existing.Id, existing.IsActive, existing.Id,
		)
	}
	return fmt.Errorf("a user with email %q already exists in Metabase; import it with `terraform import metabase_user.<name> <id>` instead of creating it", email)
}

// FindByEmail returns the user with this email (any status), or nil. Case-insensitive.
func (r *UserRepository) FindByEmail(ctx context.Context, email string) (*dtos.UserDTO, error) {
	path := fmt.Sprintf("/api/user?status=all&query=%s", url.QueryEscape(email))
	resp, err := r.client.Get(ctx, path)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var listResponse struct {
		Data []dtos.UserDTO `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&listResponse); err != nil {
		return nil, fmt.Errorf("failed to decode user search response: %w", err)
	}

	for i := range listResponse.Data {
		if strings.EqualFold(listResponse.Data[i].Email, email) {
			return &listResponse.Data[i], nil
		}
	}
	return nil, nil
}

// GetShared returns the user from ONE listing of all users, shared between
// resources. A user the listing does not have is asked for by id, so what counts
// as "not found" is the same as in Get. The same goes for one that changes page
// between two requests. Like the People page of the UI, the listing makes Metabase
// create the personal collection of the users that do not have one yet.
func (r *UserRepository) GetShared(ctx context.Context, id string) (*dtos.UserDTO, error) {
	users, err := r.all.Get(ctx, 0, func(ctx context.Context) (map[string]*dtos.UserDTO, error) {
		byId := map[string]*dtos.UserDTO{}
		for offset := 0; ; offset += usersPageSize {
			page, err := r.listPage(ctx, offset)
			if err != nil {
				return nil, err
			}
			for _, u := range page {
				byId[strconv.Itoa(u.Id)] = u
			}
			if len(page) < usersPageSize {
				return byId, nil
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if user, ok := users[id]; ok {
		return user, nil
	}
	return r.Get(ctx, id)
}

func (r *UserRepository) listPage(ctx context.Context, offset int) ([]*dtos.UserDTO, error) {
	resp, err := r.client.Get(ctx, fmt.Sprintf("/api/user?status=all&limit=%d&offset=%d", usersPageSize, offset))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var list struct {
		Data []*dtos.UserDTO `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("failed to decode user list: %w", err)
	}
	return list.Data, nil
}

func (r *UserRepository) Get(ctx context.Context, id string) (*dtos.UserDTO, error) {
	path := fmt.Sprintf("/api/user/%s", id)
	resp, err := r.client.Get(ctx, path)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var res dtos.UserDTO
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return nil, fmt.Errorf("failed to decode get response: %w", err)
	}
	return &res, nil
}

func (r *UserRepository) deactivate(ctx context.Context, id string) (bool, error) {
	path := fmt.Sprintf("/api/user/%s", id)

	resp, err := r.client.Delete(ctx, path)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	return true, nil
}

func (r *UserRepository) reactivate(ctx context.Context, id string) (bool, error) {
	path := fmt.Sprintf("/api/user/%s/reactivate", id)
	body := map[string]any{}

	resp, err := r.client.Put(ctx, path, body)
	if err != nil {
		// Idempotent: reactivating an already-active user returns 400; treat as success.
		var badRequest *metabase.BadRequestError
		if errors.As(err, &badRequest) && strings.Contains(strings.ToLower(badRequest.Message), "active user") {
			return true, nil
		}
		return false, err
	}
	defer resp.Body.Close()

	return true, nil
}

func (r *UserRepository) Update(ctx context.Context, id string, email *string, firstName *string, lastName *string, isActive *bool) (bool, error) {
	defer r.all.Invalidate()

	// PUT 404s on a deactivated user, so reactivate before editing and deactivate after.
	if isActive != nil && *isActive {
		if _, err := r.reactivate(ctx, id); err != nil {
			return false, err
		}
	}

	if email != nil || firstName != nil || lastName != nil {
		body := map[string]any{}
		if email != nil {
			body["email"] = *email
		}
		if firstName != nil {
			body["first_name"] = *firstName
		}
		if lastName != nil {
			body["last_name"] = *lastName
		}

		path := fmt.Sprintf("/api/user/%s", id)
		resp, err := r.client.Put(ctx, path, body)
		if err != nil {
			return false, err
		}
		resp.Body.Close()
	}

	if isActive != nil && !*isActive {
		if _, err := r.deactivate(ctx, id); err != nil {
			return false, err
		}
	}

	return true, nil
}

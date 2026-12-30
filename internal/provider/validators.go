// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// lowercaseValidator rejects non-lowercase values: Metabase lowercases emails
// server-side, so a mixed-case value would fail apply and orphan the user.
type lowercaseValidator struct{}

// LowercaseValidator returns a validator that requires the value to be lowercase.
func LowercaseValidator() validator.String {
	return lowercaseValidator{}
}

func (v lowercaseValidator) Description(_ context.Context) string {
	return "value must be lowercase"
}

func (v lowercaseValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v lowercaseValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	value := req.ConfigValue.ValueString()
	if value != strings.ToLower(value) {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Email must be lowercase",
			fmt.Sprintf("Metabase stores emails in lowercase. Use %q instead of %q.", strings.ToLower(value), value),
		)
	}
}

// oneOfValidator restricts a string to a fixed set of allowed values.
type oneOfValidator struct{ allowed []string }

// OneOfValidator returns a validator that accepts only the given values.
func OneOfValidator(allowed ...string) validator.String {
	return oneOfValidator{allowed: allowed}
}

func (v oneOfValidator) Description(_ context.Context) string {
	return fmt.Sprintf("value must be one of %s", strings.Join(v.allowed, ", "))
}

func (v oneOfValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v oneOfValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	value := req.ConfigValue.ValueString()
	for _, a := range v.allowed {
		if value == a {
			return
		}
	}
	resp.Diagnostics.AddAttributeError(
		req.Path,
		"Invalid value",
		fmt.Sprintf("%q must be one of: %s", value, strings.Join(v.allowed, ", ")),
	)
}

var numericID = regexp.MustCompile(`^[1-9][0-9]*$`)

// collectionOverridesValidator checks a map of collection id => permission.
type collectionOverridesValidator struct{}

func (v collectionOverridesValidator) Description(_ context.Context) string {
	return "keys must be numeric collection ids and values one of none, read, write"
}

func (v collectionOverridesValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v collectionOverridesValidator) ValidateMap(ctx context.Context, req validator.MapRequest, resp *validator.MapResponse) {
	elements := req.ConfigValue.Elements() // none if the map is null or unknown
	for _, id := range slices.Sorted(maps.Keys(elements)) {
		at := req.Path.AtMapKey(id)
		if !numericID.MatchString(id) {
			resp.Diagnostics.AddAttributeError(at, "Invalid collection id", fmt.Sprintf("%q is not a numeric collection id.", id))
		}
		value, ok := elements[id].(types.String)
		if !ok || value.IsNull() {
			resp.Diagnostics.AddAttributeError(at, "Invalid value", fmt.Sprintf("The override of collection %s has no value. Use \"none\" to deny access.", id))
			continue
		}
		result := &validator.StringResponse{}
		OneOfValidator("none", "read", "write").ValidateString(ctx, validator.StringRequest{Path: at, ConfigValue: value}, result)
		resp.Diagnostics.Append(result.Diagnostics...)
	}
}

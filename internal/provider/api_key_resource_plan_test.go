package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// The API sets last_reset_at when usage_limits change, not only on
// reset_usage. UseStateForUnknown copies the old value (often null) into the
// plan, so ModifyPlan has to mark it unknown or the apply fails with
// "Provider produced inconsistent result after apply" (issue #59).
func TestAPIKeyResource_ModifyPlan_LastResetAtWhenUsageLimitsChange(t *testing.T) {
	r := &apiKeyResource{}
	var sresp resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &sresp)

	objType := sresp.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	ulType := objType.AttributeTypes["usage_limits"].(tftypes.Object)

	str := func(v string) tftypes.Value { return tftypes.NewValue(tftypes.String, v) }
	noLimits := tftypes.NewValue(ulType, nil)
	limits := func(creditLimit int64, nextReset tftypes.Value) tftypes.Value {
		vals := map[string]tftypes.Value{}
		for name, typ := range ulType.AttributeTypes {
			vals[name] = tftypes.NewValue(typ, nil)
		}
		vals["type"] = str("cost")
		vals["credit_limit"] = tftypes.NewValue(tftypes.Number, creditLimit)
		vals["periodic_reset"] = str("monthly")
		vals["next_usage_reset_at"] = nextReset
		return tftypes.NewValue(ulType, vals)
	}
	// next_usage_reset_at is computed by the API, so it is in state but not in config.
	nextReset := str("2026-08-01T00:00:00Z")
	notSet := tftypes.NewValue(tftypes.String, nil)

	key := func(name string, usageLimits, lastResetAt tftypes.Value) tftypes.Value {
		return workspaceRaw(t, sresp, map[string]tftypes.Value{
			"id":            str("k"),
			"name":          str(name),
			"type":          str("workspace"),
			"sub_type":      str("service"),
			"usage_limits":  usageLimits,
			"last_reset_at": lastResetAt,
		})
	}

	cases := []struct {
		name        string
		state       tftypes.Value
		config      tftypes.Value
		wantUnknown bool
	}{
		{"usage_limits added", key("k", noLimits, notSet), key("k", limits(100, notSet), notSet), true},
		{"usage_limits changed", key("k", limits(100, nextReset), str("2026-07-01T00:00:00Z")), key("k", limits(200, notSet), notSet), true},
		{"usage_limits removed", key("k", limits(100, nextReset), str("2026-07-01T00:00:00Z")), key("k", noLimits, notSet), true},
		{"usage_limits unchanged", key("k", limits(100, nextReset), str("2026-07-01T00:00:00Z")), key("k", limits(100, notSet), notSet), false},
		{"only the name changed", key("k", limits(100, nextReset), str("2026-07-01T00:00:00Z")), key("renamed", limits(100, notSet), notSet), false},
		{"no usage_limits before or after", key("k", noLimits, notSet), key("renamed", noLimits, notSet), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The plan Terraform hands to ModifyPlan: config values, with
			// last_reset_at already copied from state by UseStateForUnknown.
			var stateLastReset types.String
			state := tfsdk.State{Schema: sresp.Schema, Raw: tc.state}
			state.GetAttribute(context.Background(), path.Root("last_reset_at"), &stateLastReset)
			plan := tfsdk.Plan{Schema: sresp.Schema, Raw: tc.config}
			plan.SetAttribute(context.Background(), path.Root("last_reset_at"), stateLastReset)

			req := resource.ModifyPlanRequest{
				Config: tfsdk.Config{Schema: sresp.Schema, Raw: tc.config},
				State:  state,
				Plan:   plan,
			}
			resp := &resource.ModifyPlanResponse{Plan: req.Plan}
			r.ModifyPlan(context.Background(), req, resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
			}

			var got types.String
			resp.Plan.GetAttribute(context.Background(), path.Root("last_reset_at"), &got)
			if got.IsUnknown() != tc.wantUnknown {
				t.Errorf("last_reset_at unknown = %v, want %v (planned value %v)", got.IsUnknown(), tc.wantUnknown, got)
			}
		})
	}
}

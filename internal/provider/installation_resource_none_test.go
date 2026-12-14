// Copyright 2026 Google LLC
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-github/v88/github"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const testInstallationJSON = `{"id":123,"app_slug":"org-only-app","client_id":"Iv1.abc","repository_selection":"selected","permissions":{"members":"read"},"events":[]}`

func testInstallationSchema(t *testing.T) schema.Schema {
	t.Helper()
	var resp resource.SchemaResponse
	(&installationResource{}).Schema(t.Context(), resource.SchemaRequest{}, &resp)
	return resp.Schema
}

// testInstallationRaw converts a model into the raw value of a plan, a state or a configuration.
func testInstallationRaw(t *testing.T, model installationResourceModel) tftypes.Value {
	t.Helper()
	ctx := t.Context()
	s := testInstallationSchema(t)
	state := tfsdk.State{Schema: s, Raw: tftypes.NewValue(s.Type().TerraformType(ctx), nil)}
	if diags := state.Set(ctx, &model); diags.HasError() {
		t.Fatalf("building raw value: %v", diags)
	}
	return state.Raw
}

func testInstallationModel(selection string, repos ...string) installationResourceModel {
	model := installationResourceModel{
		ID:                   types.StringValue("test-org/123"),
		InstallationID:       types.StringValue("123"),
		TargetOrg:            types.StringValue("test-org"),
		ClientID:             types.StringValue("Iv1.abc"),
		AppSlug:              types.StringValue("org-only-app"),
		SelectedRepositories: types.SetNull(types.StringType),
		RepositorySelection:  types.StringValue(selection),
		Events:               types.ListNull(types.StringType),
		Permissions:          types.MapNull(types.StringType),
		CreatedAt:            types.StringNull(),
		UpdatedAt:            types.StringNull(),
	}
	if len(repos) > 0 {
		elements := make([]attr.Value, len(repos))
		for i, repo := range repos {
			elements[i] = types.StringValue(repo)
		}
		model.SelectedRepositories = types.SetValueMust(types.StringType, elements)
	}
	return model
}

func testInstallationResource(t *testing.T, rt roundTripperFunc) *installationResource {
	t.Helper()
	client, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: rt}))
	if err != nil {
		t.Fatalf("creating client: %v", err)
	}
	return &installationResource{client: &GHClient{EnterpriseSlug: "test-ent", Client: client}}
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(bytes.NewBufferString(body)),
		Header:     make(http.Header),
	}
}

func TestNormalizeRepositorySelection(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	emptySet, _ := types.SetValueFrom(ctx, types.StringType, []string{})
	oneRepo, _ := types.SetValueFrom(ctx, types.StringType, []string{"repo1"})
	nullSet := types.SetNull(types.StringType)

	cases := []struct {
		name          string
		selection     string
		repos         types.Set
		wantSelection string
		wantRepos     types.Set
	}{
		{name: "all", selection: "all", repos: nullSet, wantSelection: "all", wantRepos: nullSet},
		{name: "selected_with_repositories", selection: "selected", repos: oneRepo, wantSelection: "selected", wantRepos: oneRepo},
		{name: "selected_null_is_none", selection: "selected", repos: nullSet, wantSelection: "none", wantRepos: nullSet},
		{name: "selected_empty_is_none", selection: "selected", repos: emptySet, wantSelection: "none", wantRepos: nullSet},
		{name: "none", selection: "none", repos: emptySet, wantSelection: "none", wantRepos: nullSet},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotSelection, gotRepos := normalizeRepositorySelection(tc.selection, tc.repos)
			if gotSelection != tc.wantSelection {
				t.Errorf("selection: got %q, want %q", gotSelection, tc.wantSelection)
			}
			if !gotRepos.Equal(tc.wantRepos) {
				t.Errorf("repositories: got %v, want %v", gotRepos, tc.wantRepos)
			}
		})
	}
}

func TestInstallationResource_ValidateConfig_None(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		model   installationResourceModel
		wantErr string
	}{
		{name: "none_without_repositories", model: testInstallationModel("none")},
		{name: "none_with_repositories", model: testInstallationModel("none", "repo1"), wantErr: "must not be set when repository_selection is 'none'"},
		{name: "selected_without_repositories", model: testInstallationModel("selected"), wantErr: "must be set when repository_selection is 'selected'"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			req := resource.ValidateConfigRequest{
				Config: tfsdk.Config{Schema: testInstallationSchema(t), Raw: testInstallationRaw(t, tc.model)},
			}
			var resp resource.ValidateConfigResponse
			(&installationResource{}).ValidateConfig(ctx, req, &resp)
			checkErrorOrDiags(t, resp.Diagnostics, tc.wantErr)
		})
	}
}

func TestInstallationResource_ModifyPlan_None(t *testing.T) {
	t.Parallel()

	otherOrg := testInstallationModel("none")
	otherOrg.TargetOrg = types.StringValue("other-org")

	cases := []struct {
		name    string
		state   *installationResourceModel
		plan    installationResourceModel
		wantErr string
	}{
		{name: "create_none", state: nil, plan: testInstallationModel("none")},
		{name: "none_unchanged", state: ptr(testInstallationModel("none")), plan: testInstallationModel("none")},
		{name: "none_to_selected", state: ptr(testInstallationModel("none")), plan: testInstallationModel("selected", "repo1")},
		{name: "selected_to_none", state: ptr(testInstallationModel("selected", "repo1")), plan: testInstallationModel("none"), wantErr: "GitHub cannot change an existing installation to 'none'"},
		{name: "all_to_none", state: ptr(testInstallationModel("all")), plan: testInstallationModel("none"), wantErr: "GitHub cannot change an existing installation to 'none'"},
		{name: "replacement_to_none", state: ptr(testInstallationModel("all")), plan: otherOrg},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			s := testInstallationSchema(t)
			stateRaw := tftypes.NewValue(s.Type().TerraformType(ctx), nil)
			if tc.state != nil {
				stateRaw = testInstallationRaw(t, *tc.state)
			}
			req := resource.ModifyPlanRequest{
				State: tfsdk.State{Schema: s, Raw: stateRaw},
				Plan:  tfsdk.Plan{Schema: s, Raw: testInstallationRaw(t, tc.plan)},
			}
			var resp resource.ModifyPlanResponse
			(&installationResource{}).ModifyPlan(ctx, req, &resp)
			checkErrorOrDiags(t, resp.Diagnostics, tc.wantErr)
		})
	}
}

func TestInstallationResource_Create_None(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	var body map[string]any
	r := testInstallationResource(t, func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/enterprises/test-ent/apps/organizations/test-org/installations") {
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Errorf("decoding request body: %v", err)
		}
		// GitHub reports an installation with no repositories as "selected".
		return jsonResponse(http.StatusCreated, testInstallationJSON), nil
	})

	plan := testInstallationModel("none")
	plan.ID, plan.InstallationID, plan.AppSlug = types.StringUnknown(), types.StringUnknown(), types.StringUnknown()
	s := testInstallationSchema(t)
	req := resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: testInstallationRaw(t, plan)}}
	resp := resource.CreateResponse{State: tfsdk.State{Schema: s, Raw: tftypes.NewValue(s.Type().TerraformType(ctx), nil)}}
	r.Create(ctx, req, &resp)
	checkErrorOrDiags(t, resp.Diagnostics, "")

	if got := body["repository_selection"]; got != "none" {
		t.Errorf("request repository_selection: got %v, want none", got)
	}
	if _, ok := body["repositories"]; ok {
		t.Errorf("request must not list repositories, got %v", body["repositories"])
	}

	var state installationResourceModel
	checkErrorOrDiags(t, resp.State.Get(ctx, &state), "")
	if got := state.RepositorySelection.ValueString(); got != "none" {
		t.Errorf("state repository_selection: got %q, want none", got)
	}
	if !state.SelectedRepositories.IsNull() {
		t.Errorf("state selected_repositories: got %v, want null", state.SelectedRepositories)
	}
	if got := state.ID.ValueString(); got != "test-org/123" {
		t.Errorf("state id: got %q, want test-org/123", got)
	}
}

func TestInstallationResource_Read_NoRepositories(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		repositories  string
		wantSelection string
		wantRepos     int
	}{
		{name: "no_repositories_is_none", repositories: `[]`, wantSelection: "none", wantRepos: 0},
		{name: "repositories_stay_selected", repositories: `[{"name":"repo1"}]`, wantSelection: "selected", wantRepos: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			r := testInstallationResource(t, func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/installations/123/repositories") {
					return jsonResponse(http.StatusOK, tc.repositories), nil
				}
				return jsonResponse(http.StatusOK, "["+testInstallationJSON+"]"), nil
			})

			// The state of an import: only the ID is known.
			prior := installationResourceModel{
				ID:                   types.StringValue("test-org/123"),
				SelectedRepositories: types.SetNull(types.StringType),
				Events:               types.ListNull(types.StringType),
				Permissions:          types.MapNull(types.StringType),
			}
			s := testInstallationSchema(t)
			raw := testInstallationRaw(t, prior)
			req := resource.ReadRequest{State: tfsdk.State{Schema: s, Raw: raw}}
			resp := resource.ReadResponse{State: tfsdk.State{Schema: s, Raw: raw}}
			r.Read(ctx, req, &resp)
			checkErrorOrDiags(t, resp.Diagnostics, "")

			var state installationResourceModel
			checkErrorOrDiags(t, resp.State.Get(ctx, &state), "")
			if got := state.RepositorySelection.ValueString(); got != tc.wantSelection {
				t.Errorf("repository_selection: got %q, want %q", got, tc.wantSelection)
			}
			if got := len(state.SelectedRepositories.Elements()); got != tc.wantRepos {
				t.Errorf("selected_repositories: got %d, want %d", got, tc.wantRepos)
			}
			if tc.wantRepos == 0 && !state.SelectedRepositories.IsNull() {
				t.Errorf("selected_repositories: got %v, want null", state.SelectedRepositories)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

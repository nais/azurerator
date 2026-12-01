package client

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	v1 "github.com/nais/liberator/pkg/apis/nais.io/v1"
	msgraph "github.com/nais/msgraph.go/v1.0"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nais/azureator/pkg/azure/permissions"
	"github.com/nais/azureator/pkg/config"
	"github.com/nais/azureator/pkg/transaction"
)

func TestDelete(t *testing.T) {
	const matchingApp = `{"value":[{"id":"object-id","appId":"client-id"}]}`
	tests := []struct {
		name         string
		listStatus   int
		listBody     string
		deleteStatus int
		deleteCode   string
		wantError    bool
	}{
		{"deletes a matching application", 200, matchingApp, 204, "", false},
		{"ignores a stale matching application", 200, matchingApp, 404, "Request_ResourceNotFound", false},
		{"ignores an empty list", 200, `{"value":[]}`, 0, "", false},
		{"returns lookup failures", 500, `{"error":{"code":"InternalServerError","message":"test error"}}`, 0, "", true},
		{"returns unrelated not found delete failures", 200, matchingApp, 404, "SomeOtherNotFound", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodGet:
					assert.Equal(t, "displayName eq 'regression-delete-app'", r.URL.Query().Get("$filter"))
					w.WriteHeader(tt.listStatus)
					_, err := w.Write([]byte(tt.listBody))
					assert.NoError(t, err)
				case http.MethodDelete:
					if tt.deleteStatus == 0 {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.WriteHeader(tt.deleteStatus)
					if tt.deleteStatus != http.StatusNoContent {
						assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
							"error": map[string]string{"code": tt.deleteCode, "message": "test error"},
						}))
					}
				default:
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer server.Close()

			baseURL, err := url.Parse(server.URL)
			require.NoError(t, err)
			httpClient := &http.Client{Transport: deleteTestTransport{baseURL: baseURL, next: http.DefaultTransport}}
			c := Client{
				config:      &config.AzureConfig{Pagination: config.AzurePagination{MaxPages: 1}},
				graphClient: msgraph.NewClient(httpClient),
			}
			tx := transaction.Transaction{
				Ctx:           t.Context(),
				ExistsInAzure: true,
				Instance: &v1.AzureAdApplication{
					Status: v1.AzureAdApplicationStatus{ClientId: "client-id", ObjectId: "object-id"},
				},
				UniformResourceName: "regression-delete-app",
				Logger:              *log.NewEntry(log.New()),
			}

			err = c.Delete(tx)
			if tt.wantError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			expected := []string{"GET /v1.0/applications"}
			if tt.deleteStatus != 0 {
				expected = append(expected, "DELETE /v1.0/applications/object-id")
			}
			assert.Equal(t, expected, requests)
		})
	}
}

type deleteTestTransport struct {
	baseURL *url.URL
	next    http.RoundTripper
}

func (t deleteTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme = t.baseURL.Scheme
	r.URL.Host = t.baseURL.Host
	return t.next.RoundTrip(r)
}

func TestUpdateRemovesObsoletePermissionsBeforeGroupAssignment(t *testing.T) {
	tests := []struct {
		name           string
		obsoleteRoles  string
		obsoleteScopes string
		want           []string
	}{
		{"without obsolete permissions", "", "", []string{"update app", "update redirect URIs", "update pre-authorized apps", "assign group"}},
		{
			"removes obsolete roles and scopes in one patch before group assignment",
			`,{"id":"11111111-0000-0000-0000-000000000001","value":"legacy-user","isEnabled":true,"allowedMemberTypes":["User"]}` +
				`,{"id":"11111111-0000-0000-0000-000000000002","value":"legacy-mixed","isEnabled":true,"allowedMemberTypes":["User","Application"]}`,
			`,{"id":"11111111-0000-0000-0000-000000000003","value":"legacy-scope","isEnabled":true,"type":"Admin"}`,
			[]string{"update app", "update redirect URIs", "update pre-authorized apps", "remove permissions", "assign group"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var app map[string]any
			require.NoError(t, json.Unmarshal([]byte(`{
				"id":"object-id","appId":"client-id","displayName":"regression-update-app",
				"groupMembershipClaims":"SecurityGroup",
				"api":{"oauth2PermissionScopes":[{"id":"`+permissions.DefaultPermissionScopeId+`","value":"`+permissions.DefaultPermissionScopeValue+`","isEnabled":true,"type":"Admin"}`+tt.obsoleteScopes+`]},
				"appRoles":[{"id":"`+permissions.DefaultAppRoleId+`","value":"`+permissions.DefaultAppRoleValue+`","isEnabled":true,"allowedMemberTypes":["Application"]}`+tt.obsoleteRoles+`]
			}`), &app))
			assignments := []any{}
			var events []string

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if r.Method == http.MethodPatch || r.Method == http.MethodPost {
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				}
				reply := func(status int, v any) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					assert.NoError(t, json.NewEncoder(w).Encode(v))
				}
				const sp = "/v1.0/servicePrincipals/sp-id"

				switch r.Method + " " + r.URL.Path {
				case "GET /v1.0/applications":
					reply(http.StatusOK, map[string]any{"value": []any{app}})
				case "PATCH /v1.0/applications/object-id":
					api, _ := body["api"].(map[string]any)
					if _, ok := body["displayName"]; ok {
						events = append(events, "update app")
					} else if _, ok := body["web"]; ok {
						events = append(events, "update redirect URIs")
					} else if _, ok := api["preAuthorizedApplications"]; ok {
						events = append(events, "update pre-authorized apps")
					} else {
						events = append(events, "remove permissions")
					}
					if roles, ok := body["appRoles"]; ok {
						app["appRoles"] = roles
					}
					w.WriteHeader(http.StatusNoContent)
				case "GET /v1.0/servicePrincipals":
					reply(http.StatusOK, map[string]any{"value": []any{map[string]any{"id": "sp-id", "appId": "client-id"}}})
				case "GET /v1.0/applications/object-id/owners", "GET " + sp + "/owners":
					reply(http.StatusOK, map[string]any{"value": []any{map[string]any{"id": "sp-id"}}})
				case "GET /v1.0/oauth2PermissionGrants":
					reply(http.StatusOK, map[string]any{"value": []any{}})
				case "POST /v1.0/oauth2PermissionGrants":
					reply(http.StatusCreated, body)
				case "GET /v1.0/groups/group-id":
					reply(http.StatusOK, map[string]any{"id": "group-id", "displayName": "regression-group"})
				case "GET " + sp + "/appRoleAssignedTo":
					reply(http.StatusOK, map[string]any{"value": assignments})
				case "POST " + sp + "/appRoleAssignedTo":
					if body["principalType"] == "Group" {
						events = append(events, "assign group")
						// Graph rejects all-zero group assignments while any role accepts User members.
						for _, role := range app["appRoles"].([]any) {
							if slices.Contains(role.(map[string]any)["allowedMemberTypes"].([]any), "User") {
								reply(http.StatusBadRequest, map[string]any{"error": map[string]string{"code": "Request_BadRequest"}})
								return
							}
						}
					}
					body["id"] = "assignment-" + body["principalId"].(string)
					assignments = append(assignments, body)
					reply(http.StatusCreated, body)
				default:
					t.Errorf("unexpected Graph request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			baseURL, err := url.Parse(server.URL)
			require.NoError(t, err)
			httpClient := &http.Client{Transport: deleteTestTransport{baseURL: baseURL, next: http.DefaultTransport}}
			c := Client{
				config: &config.AzureConfig{
					Pagination: config.AzurePagination{MaxPages: 1},
					Features:   config.AzureFeatures{GroupsAssignment: config.GroupsAssignment{Enabled: true}},
				},
				httpClient:  httpClient,
				graphClient: msgraph.NewClient(httpClient),
			}
			tx := transaction.Transaction{
				Ctx:           t.Context(),
				ExistsInAzure: true,
				Instance: &v1.AzureAdApplication{
					Spec:   v1.AzureAdApplicationSpec{Claims: &v1.AzureAdClaims{Groups: []v1.AzureAdGroup{{ID: "group-id"}}}},
					Status: v1.AzureAdApplicationStatus{ClientId: "client-id", ObjectId: "object-id", ServicePrincipalId: "sp-id"},
				},
				UniformResourceName: "regression-update-app",
				Logger:              *log.NewEntry(log.New()),
			}

			_, err = c.Update(tx)
			require.NoError(t, err)
			assert.Equal(t, tt.want, events)
		})
	}
}

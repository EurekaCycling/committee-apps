package endpoints

import (
	"testing"

	"github.com/aws/aws-lambda-go/events"
)

func requestWithClaims(claims map[string]interface{}) events.APIGatewayProxyRequest {
	return events.APIGatewayProxyRequest{
		RequestContext: events.APIGatewayProxyRequestContext{
			Authorizer: map[string]interface{}{"claims": claims},
		},
	}
}

func TestCallerFromRequest(t *testing.T) {
	caller := CallerFromRequest(requestWithClaims(map[string]interface{}{
		"sub":         "abc",
		"email":       "Jo@Example.com",
		"custom:role": "treasurer",
	}))
	if caller.Sub != "abc" || caller.Email != "jo@example.com" || caller.Role != "treasurer" {
		t.Fatalf("unexpected caller: %+v", caller)
	}
}

func TestCallerFromRequestWithoutAuthoriser(t *testing.T) {
	caller := CallerFromRequest(events.APIGatewayProxyRequest{})
	if caller.HasRole(CommitteeRoles) {
		t.Fatal("caller without claims must not have a role")
	}
}

func TestHasRole(t *testing.T) {
	tests := []struct {
		name    string
		caller  Caller
		allowed []string
		want    bool
	}{
		{"committee allowed", Caller{Sub: "1", Role: RoleCommittee}, CommitteeRoles, true},
		{"admin is committee", Caller{Sub: "1", Role: RoleAdmin}, CommitteeRoles, true},
		{"member denied", Caller{Sub: "1", Role: RoleMember}, CommitteeRoles, false},
		{"committee not treasurer", Caller{Sub: "1", Role: RoleCommittee}, TreasurerRoles, false},
		{"admin not treasurer", Caller{Sub: "1", Role: RoleAdmin}, TreasurerRoles, false},
		{"no role", Caller{Sub: "1"}, CommitteeRoles, false},
		{"no sub", Caller{Role: RoleTreasurer}, TreasurerRoles, false},
		{"empty allow list", Caller{Sub: "1", Role: RoleTreasurer}, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.caller.HasRole(tt.allowed); got != tt.want {
				t.Fatalf("HasRole() = %v, want %v", got, tt.want)
			}
		})
	}
}

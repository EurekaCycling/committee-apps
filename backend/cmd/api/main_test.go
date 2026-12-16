package main

import (
	"context"
	"testing"

	"github.com/aws/aws-lambda-go/events"
)

func TestEveryRouteHasRoles(t *testing.T) {
	for key, r := range routes {
		if len(r.roles) == 0 {
			t.Errorf("route %s has no roles; it would be unreachable", key)
		}
	}
}

func TestHandleRequestForbidsWrongRole(t *testing.T) {
	tests := []struct {
		name     string
		method   string
		resource string
		claims   map[string]interface{}
	}{
		{"no claims", "GET", "/hello", nil},
		{"member on committee route", "GET", "/documents/list", map[string]interface{}{"sub": "1", "custom:role": "member"}},
		{"committee on treasurer route", "GET", "/ledger", map[string]interface{}{"sub": "1", "custom:role": "committee"}},
		{"admin on treasurer route", "POST", "/termdeposits", map[string]interface{}{"sub": "1", "custom:role": "admin"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := events.APIGatewayProxyRequest{
				HTTPMethod: tt.method,
				Resource:   tt.resource,
				RequestContext: events.APIGatewayProxyRequestContext{
					Authorizer: map[string]interface{}{"claims": tt.claims},
				},
			}
			resp, err := handleRequest(context.Background(), request)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resp.StatusCode != 403 {
				t.Fatalf("status = %d, want 403", resp.StatusCode)
			}
		})
	}
}

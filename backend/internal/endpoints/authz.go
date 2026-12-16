package endpoints

import (
	"strings"

	"github.com/aws/aws-lambda-go/events"
)

// Roles stored in the Cognito custom:role attribute.
const (
	RoleMember    = "member"
	RoleCommittee = "committee"
	RoleTreasurer = "treasurer"
	RoleAdmin     = "admin"
)

// Role groups used by the API router.
var (
	CommitteeRoles = []string{RoleCommittee, RoleTreasurer, RoleAdmin}
	TreasurerRoles = []string{RoleTreasurer}
	AdminRoles     = []string{RoleAdmin}
)

// Caller is the authenticated user, taken from the Cognito authoriser claims.
type Caller struct {
	Sub   string
	Email string
	Role  string
}

func CallerFromRequest(request events.APIGatewayProxyRequest) Caller {
	claims, _ := request.RequestContext.Authorizer["claims"].(map[string]interface{})
	claim := func(key string) string {
		value, _ := claims[key].(string)
		return value
	}
	return Caller{
		Sub:   claim("sub"),
		Email: strings.ToLower(claim("email")),
		Role:  claim("custom:role"),
	}
}

// HasRole fails closed: a caller with no role, or an empty allow list, is denied.
func (c Caller) HasRole(allowed []string) bool {
	if c.Sub == "" || c.Role == "" {
		return false
	}
	for _, role := range allowed {
		if c.Role == role {
			return true
		}
	}
	return false
}

func ForbiddenResponse(headers map[string]string) events.APIGatewayProxyResponse {
	return events.APIGatewayProxyResponse{
		Body:       `{"error": "Forbidden"}`,
		StatusCode: 403,
		Headers:    headers,
	}
}

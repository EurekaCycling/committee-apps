package main

import (
	"context"
	"fmt"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/eureka-cycling/committee-apps/backend/internal/endpoints"
	"github.com/eureka-cycling/committee-apps/backend/internal/storage"
)

var (
	storageProv storage.StorageProvider
	dataProv    storage.StorageProvider
)
var signingSecret string

func init() {
	bucketName := os.Getenv("DOCUMENTS_BUCKET_NAME")
	prov, err := storage.NewS3StorageProvider(context.Background(), bucketName)
	if err != nil {
		panic(err)
	}
	storageProv = prov

	dataBucketName := os.Getenv("DATA_BUCKET_NAME")
	dprov, err := storage.NewS3StorageProvider(context.Background(), dataBucketName)
	if err != nil {
		panic(err)
	}
	dataProv = dprov
}

type route struct {
	handler endpoints.HandlerFunc
	roles   []string
}

// Roles mirror the frontend ProtectedRoute rules; they are enforced here
// because any Cognito user can call the API directly.
var routes = map[string]route{
	"GET:/hello":                     {handler: endpoints.Hello, roles: endpoints.CommitteeRoles},
	"GET:/documents/list":            {handler: endpoints.DocumentsList, roles: endpoints.CommitteeRoles},
	"GET:/documents/upload/presign":  {handler: endpoints.DocumentsUploadPresign, roles: endpoints.CommitteeRoles},
	"GET:/documents/view":            {handler: endpoints.DocumentsView, roles: endpoints.CommitteeRoles},
	"POST:/documents/save":           {handler: endpoints.DocumentsSave, roles: endpoints.CommitteeRoles},
	"POST:/documents/mkdir":          {handler: endpoints.DocumentsMkdir, roles: endpoints.CommitteeRoles},
	"GET:/ledger":                    {handler: endpoints.LedgerGet, roles: endpoints.TreasurerRoles},
	"GET:/ledger/pdf":                {handler: endpoints.LedgerPdf, roles: endpoints.TreasurerRoles},
	"POST:/ledger":                   {handler: endpoints.LedgerPost, roles: endpoints.TreasurerRoles},
	"POST:/ledger/transactions":      {handler: endpoints.LedgerTransactionsPost, roles: endpoints.TreasurerRoles},
	"POST:/ledger/transactions/edit": {handler: endpoints.LedgerTransactionsEditPost, roles: endpoints.TreasurerRoles},
	"POST:/ledger/import":            {handler: endpoints.LedgerImport, roles: endpoints.TreasurerRoles},
	"POST:/ledger/import/bank":       {handler: endpoints.LedgerBankImport, roles: endpoints.TreasurerRoles},
	"GET:/ledger/categories":         {handler: endpoints.LedgerCategoriesGet, roles: endpoints.TreasurerRoles},
	"POST:/ledger/categories":        {handler: endpoints.LedgerCategoriesPost, roles: endpoints.TreasurerRoles},
	"GET:/reports/financial":         {handler: endpoints.FinancialReportGet, roles: endpoints.CommitteeRoles},
	"GET:/termdeposits":              {handler: endpoints.TermDepositGet, roles: endpoints.TreasurerRoles},
	"POST:/termdeposits":             {handler: endpoints.TermDepositPost, roles: endpoints.TreasurerRoles},
	"GET:/reimbursement":             {handler: endpoints.ReimbursementListGet, roles: endpoints.CommitteeRoles},
	"POST:/reimbursements":           {handler: endpoints.ReimbursementsPost, roles: endpoints.CommitteeRoles},
}

func handleRequest(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	headers := endpoints.DefaultHeaders()
	deps := endpoints.Dependencies{
		Storage:       storageProv,
		Data:          dataProv,
		SigningSecret: signingSecret,
		Headers:       headers,
	}

	key := request.HTTPMethod + ":" + request.Resource
	route, ok := routes[key]
	if !ok {
		return events.APIGatewayProxyResponse{
			Body:       `{"error": "Not Found"}`,
			StatusCode: 404,
			Headers:    headers,
		}, nil
	}

	caller := endpoints.CallerFromRequest(request)
	if !caller.HasRole(route.roles) {
		fmt.Printf("Forbidden: %s role=%q sub=%q\n", key, caller.Role, caller.Sub)
		return endpoints.ForbiddenResponse(headers), nil
	}

	return route.handler(ctx, request, deps)
}

func main() {
	lambda.Start(handleRequest)
}

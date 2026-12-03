// Package ledgerclient is Core's client of the Ledger. Every call carries
// the tenant of its context and has a span.
package ledgerclient

import (
	"context"

	"connectrpc.com/connect"

	"github.com/raphi011/cbs/api/gen/cbs/ledger/v1/ledgerv1connect"
	"github.com/raphi011/cbs/platform/telemetry"
	"github.com/raphi011/cbs/platform/tenant"
)

func New(httpClient connect.HTTPClient, baseURL string) ledgerv1connect.LedgerServiceClient {
	withTenant := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			tenantID, ok := tenant.From(ctx)
			if !ok {
				return nil, connect.NewError(connect.CodeUnauthenticated, tenant.ErrNoTenant)
			}
			req.Header().Set(tenant.Header, tenantID.String())
			return next(ctx, req)
		}
	})
	return ledgerv1connect.NewLedgerServiceClient(httpClient, baseURL, connect.WithInterceptors(telemetry.Interceptor(), withTenant))
}

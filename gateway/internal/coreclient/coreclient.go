// Package coreclient is the Gateway's client of Core's listener for the
// platform's services. The HTTP client presents the Gateway's certificate;
// every call carries the tenant of its context and has a span.
package coreclient

import (
	"context"

	"connectrpc.com/connect"

	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
	"github.com/raphi011/cbs/platform/telemetry"
	"github.com/raphi011/cbs/platform/tenant"
)

func New(httpClient connect.HTTPClient, baseURL string) corev1connect.CoreServiceClient {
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
	return corev1connect.NewCoreServiceClient(httpClient, baseURL, connect.WithInterceptors(telemetry.Interceptor(), withTenant))
}

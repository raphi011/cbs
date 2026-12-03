package telemetry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/types/known/emptypb"
)

// A call through the interceptor on both sides is one trace: a client span,
// and a server span whose parent it is. A failed call marks both.
func TestInterceptor(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	otel.SetTextMapPropagator(propagation.TraceContext{})

	const procedure = "/pkg.Service/Do"
	fail := false
	mux := http.NewServeMux()
	mux.Handle(procedure, connect.NewUnaryHandler(procedure, func(context.Context, *connect.Request[emptypb.Empty]) (*connect.Response[emptypb.Empty], error) {
		if fail {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("nothing"))
		}
		return connect.NewResponse(&emptypb.Empty{}), nil
	}, connect.WithInterceptors(Interceptor())))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := connect.NewClient[emptypb.Empty, emptypb.Empty](http.DefaultClient, srv.URL+procedure, connect.WithInterceptors(Interceptor()))

	for _, fail = range []bool{false, true} {
		recorder.Reset()
		if _, err := client.CallUnary(context.Background(), connect.NewRequest(&emptypb.Empty{})); (err != nil) != fail {
			t.Fatalf("call: %v", err)
		}
		spans := recorder.Ended() // the server's ends first
		if len(spans) != 2 {
			t.Fatalf("%d spans, want 2", len(spans))
		}
		server, caller := spans[0], spans[1]
		if server.SpanKind() != trace.SpanKindServer || caller.SpanKind() != trace.SpanKindClient ||
			server.Name() != "pkg.Service/Do" || caller.Name() != server.Name() ||
			server.SpanContext().TraceID() != caller.SpanContext().TraceID() || server.Parent().SpanID() != caller.SpanContext().SpanID() {
			t.Errorf("spans: server %v (parent %v), client %v", server, server.Parent(), caller)
		}
		for _, span := range spans {
			if got := span.Status(); (got.Code == codes.Error) != fail || (fail && got.Description != "not_found") {
				t.Errorf("status of the %v span: %v, failed call: %v", span.SpanKind(), got, fail)
			}
		}
	}
}

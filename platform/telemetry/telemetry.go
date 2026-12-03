// Package telemetry sets up logging and OpenTelemetry for a service binary.
package telemetry

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Interceptor gives every unary call a span named after its procedure, on
// the client and on the server. A client sends the span's traceparent; a
// server continues the trace of the one it receives. A failed call sets the
// span's status and its Connect code.
func Interceptor() connect.UnaryInterceptorFunc {
	tracer := otel.Tracer("github.com/raphi011/cbs/platform/telemetry")
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			carrier, kind := propagation.HeaderCarrier(req.Header()), trace.SpanKindClient
			if !req.Spec().IsClient {
				ctx, kind = otel.GetTextMapPropagator().Extract(ctx, carrier), trace.SpanKindServer
			}
			ctx, span := tracer.Start(ctx, strings.TrimPrefix(req.Spec().Procedure, "/"), trace.WithSpanKind(kind))
			defer span.End()
			if req.Spec().IsClient {
				otel.GetTextMapPropagator().Inject(ctx, carrier)
			}
			resp, err := next(ctx, req)
			if err != nil {
				span.SetStatus(codes.Error, connect.CodeOf(err).String())
			}
			return resp, err
		}
	}
}

// Setup makes a JSON handler on logs the default of slog and installs the
// global tracer provider, meter provider and W3C propagator. Traces and
// metrics are exported over OTLP/HTTP, configured by the standard
// OTEL_EXPORTER_OTLP_* variables, when OTEL_EXPORTER_OTLP_ENDPOINT is set.
// Without it nothing is exported and instruments record into nothing.
// The returned function flushes and stops the exporters.
func Setup(ctx context.Context, service string, logs io.Writer) (shutdown func(context.Context) error, err error) {
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)).With("service", service))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		return func(context.Context) error { return nil }, nil
	}
	res, err := resource.New(ctx, resource.WithFromEnv(), resource.WithTelemetrySDK(),
		resource.WithAttributes(attribute.String("service.name", service)))
	if err != nil {
		return nil, err
	}
	traces, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}
	metrics, err := otlpmetrichttp.New(ctx)
	if err != nil {
		return nil, errors.Join(err, traces.Shutdown(ctx))
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(traces), sdktrace.WithResource(res))
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metrics)), sdkmetric.WithResource(res))
	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)
	return func(ctx context.Context) error {
		return errors.Join(tp.Shutdown(ctx), mp.Shutdown(ctx))
	}, nil
}

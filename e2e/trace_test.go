package e2e

import (
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// A command is one trace across both services: Core's handler, Core's call
// to the Ledger below it, and the Ledger's handler below that.
func TestTrace(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	e := newEnv(t)
	approval := e.requestOpen(e.known(party))
	recorder.Reset() // the bootstrap's calls, and the request, which stays in Core
	e.approve(approval)

	spans := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range recorder.Ended() {
		spans[s.SpanKind().String()+" "+s.Name()] = s
	}
	core := spans["server cbs.core.v1.CoreService/Approve"]
	call := spans["client cbs.ledger.v1.LedgerService/OpenAccount"]
	ledger := spans["server cbs.ledger.v1.LedgerService/OpenAccount"]
	if core == nil || call == nil || ledger == nil || len(spans) != 3 {
		t.Fatalf("spans: %v", spans)
	}
	if call.Parent().SpanID() != core.SpanContext().SpanID() || ledger.Parent().SpanID() != call.SpanContext().SpanID() ||
		ledger.SpanContext().TraceID() != core.SpanContext().TraceID() || core.Parent().IsValid() || ledger.SpanKind() != trace.SpanKindServer {
		t.Errorf("not one trace from Core's handler down: core %v, call %v (parent %v), ledger %v (parent %v)",
			core.SpanContext(), call.SpanContext(), call.Parent(), ledger.SpanContext(), ledger.Parent())
	}
}

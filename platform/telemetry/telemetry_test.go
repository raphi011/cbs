package telemetry

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
)

// With an endpoint set, a span and a counter reach the collector by the time
// shutdown returns, and the log line is JSON with the service name.
func TestSetupExports(t *testing.T) {
	var mu sync.Mutex
	got := map[string]bool{}
	// An export counts when it carries what the test recorded: the name is
	// readable in the Protobuf body.
	collector := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got[r.URL.Path] = got[r.URL.Path] || bytes.Contains(body, []byte("test.recorded"))
		mu.Unlock()
	}))
	defer collector.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)

	ctx := context.Background()
	var logs bytes.Buffer
	shutdown, err := Setup(ctx, "svc", &logs)
	if err != nil {
		t.Fatal(err)
	}
	slog.Info("hello")
	if line := logs.String(); !strings.Contains(line, `"service":"svc"`) || !strings.Contains(line, `"msg":"hello"`) {
		t.Errorf("log line %q", line)
	}
	_, span := otel.Tracer("test").Start(ctx, "test.recorded")
	span.End()
	counter, err := otel.Meter("test").Int64Counter("test.recorded")
	if err != nil {
		t.Fatal(err)
	}
	counter.Add(ctx, 1)
	if err := shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !got["/v1/traces"] || !got["/v1/metrics"] {
		t.Errorf("collector received the span and the counter at %v, want /v1/traces and /v1/metrics", got)
	}
}

func TestSetupWithoutEndpoint(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	shutdown, err := Setup(context.Background(), "svc", &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Package hookhost serves cbs.ports.v1.HookService to Core: the place a
// tenant's pre-commit hooks run. Core asks it about a command before the
// Ledger; the providers behind it, their addresses and their secrets are
// the Gateway's. Its hooks are the simulated screening and, after it, the
// fraud scorer (gateway/internal/fraud).
package hookhost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"

	portsv1 "github.com/raphi011/cbs/api/gen/cbs/ports/v1"
	"github.com/raphi011/cbs/api/gen/cbs/ports/v1/portsv1connect"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/mtls"
	"github.com/raphi011/cbs/platform/telemetry"
	"github.com/raphi011/cbs/platform/tenant"
)

// Hook decides on one command of a tenant.
type Hook func(ctx context.Context, tenantID id.ID, req *portsv1.PreCommitRequest) (*portsv1.PreCommitResponse, error)

type Config struct {
	Addr string
	// TLS is the host's certificate and the CA of its callers'; Allow says
	// which caller may ask.
	TLS   mtls.Files
	Allow mtls.Allow
	Hook  Hook
}

// SimulatedMatch is the reason of the simulated screening's veto.
const SimulatedMatch = "sanctions_match"

// Simulated is the simulated screening hook, for dev and tests: it vetoes a
// payment whose counterparty has one of the denied names, whatever its case
// and the space around it. It keeps nothing, so it answers the same every
// time it is asked about a command.
func Simulated(denied []string) Hook {
	name := func(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }
	list := map[string]bool{}
	for _, d := range denied {
		list[name(d)] = true
	}
	return func(_ context.Context, _ id.ID, req *portsv1.PreCommitRequest) (*portsv1.PreCommitResponse, error) {
		if n := name(req.GetCounterpartyName()); n != "" && list[n] {
			return &portsv1.PreCommitResponse{
				Verdict: portsv1.Verdict_VERDICT_VETO, Reason: SimulatedMatch, Reference: "SIM-" + req.GetDecisionKey(),
			}, nil
		}
		return &portsv1.PreCommitResponse{Verdict: portsv1.Verdict_VERDICT_ALLOW}, nil
	}
}

// First asks the hooks in order and answers with the first veto. Without
// one it answers as the last hook did. A hook that fails is no answer: Core
// applies the type's failure policy.
func First(hooks ...Hook) Hook {
	return func(ctx context.Context, tenantID id.ID, req *portsv1.PreCommitRequest) (resp *portsv1.PreCommitResponse, err error) {
		for _, hook := range hooks {
			if resp, err = hook(ctx, tenantID, req); err != nil || resp.GetVerdict() != portsv1.Verdict_VERDICT_ALLOW {
				return resp, err
			}
		}
		return resp, nil
	}
}

type service struct{ hook Hook }

func (s service) PreCommit(ctx context.Context, req *connect.Request[portsv1.PreCommitRequest]) (*connect.Response[portsv1.PreCommitResponse], error) {
	tenantID, ok := tenant.From(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, tenant.ErrNoTenant)
	}
	if req.Msg.GetDecisionKey() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("decision_key: must be set"))
	}
	resp, err := s.hook(ctx, tenantID, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// Handler returns the path and the HTTP handler of the HookService. It must
// run behind a listener with mutual TLS and mtls.Allow: the tenant in the
// request's header is trusted.
func Handler(hook Hook, opts ...connect.HandlerOption) (string, http.Handler) {
	prefix, h := portsv1connect.NewHookServiceHandler(service{hook}, opts...)
	errs := connect.NewErrorWriter()
	return prefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenantID, err := tenant.HeaderResolver{}.Resolve(r)
		if err != nil {
			_ = errs.Write(w, r, connect.NewError(connect.CodeUnauthenticated, errors.New("a tenant is needed")))
			return
		}
		h.ServeHTTP(w, r.WithContext(tenant.With(r.Context(), tenantID)))
	})
}

// Run serves the hooks until ctx is done.
func Run(ctx context.Context, cfg Config) error {
	if len(cfg.Allow) == 0 {
		return errors.New("hooks: an allow-list is needed: without one every caller is refused")
	}
	tlsConfig, err := cfg.TLS.Server()
	if err != nil {
		return fmt.Errorf("hooks: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle(Handler(cfg.Hook, connect.WithInterceptors(telemetry.Interceptor())))
	server := &http.Server{Handler: cfg.Allow.Handler(mux), TLSConfig: tlsConfig, ReadHeaderTimeout: 10 * time.Second}
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "hooks: serving", "addr", listener.Addr().String())
	served := make(chan error, 1)
	go func() { served <- server.ServeTLS(listener, "", "") }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	// The commands under way get their answer.
	grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return server.Shutdown(grace)
}

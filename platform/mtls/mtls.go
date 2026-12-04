// Package mtls is the transport between services: TLS 1.3 with a
// certificate on both sides, and an allow-list of which caller may call
// which operation. A caller is named by its certificate's common name.
package mtls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"

	"connectrpc.com/connect"
)

// Files names a service's certificate, its key, and the CA that signed the
// certificates of its peers. All are PEM files.
type Files struct{ CA, Cert, Key string }

// Optional is the three files as a binary's flags give them: nil if none is
// named, an error if only some are.
func Optional(ca, cert, key string) (*Files, error) {
	switch {
	case ca == "" && cert == "" && key == "":
		return nil, nil
	case ca == "" || cert == "" || key == "":
		return nil, errors.New("mtls: the CA, the certificate and the key must be given together")
	}
	return &Files{CA: ca, Cert: cert, Key: key}, nil
}

func (f Files) config() (*tls.Config, *x509.CertPool, error) {
	cert, err := tls.LoadX509KeyPair(f.Cert, f.Key)
	if err != nil {
		return nil, nil, fmt.Errorf("mtls: certificate: %w", err)
	}
	pem, err := os.ReadFile(f.CA)
	if err != nil {
		return nil, nil, fmt.Errorf("mtls: CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, nil, fmt.Errorf("mtls: CA: no certificate in %s", f.CA)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}, pool, nil
}

// Server is the configuration of a listener that accepts only callers with
// a certificate of the CA.
func (f Files) Server() (*tls.Config, error) {
	cfg, pool, err := f.config()
	if err != nil {
		return nil, err
	}
	cfg.ClientCAs, cfg.ClientAuth = pool, tls.RequireAndVerifyClientCert
	return cfg, nil
}

// Client is the configuration of a caller that presents its certificate and
// accepts only servers with a certificate of the CA.
func (f Files) Client() (*tls.Config, error) {
	cfg, pool, err := f.config()
	if err != nil {
		return nil, err
	}
	cfg.RootCAs = pool
	return cfg, nil
}

// Allow lists, per caller, the operations it may call: the last element of
// the request path, which for a Connect service is the method name. "*" is
// every operation.
type Allow map[string][]string

// ParseAllow reads the form caller=Operation,Operation;caller=*.
func ParseAllow(s string) (Allow, error) {
	allow := Allow{}
	for entry := range strings.SplitSeq(s, ";") {
		caller, operations, ok := strings.Cut(entry, "=")
		if _, twice := allow[caller]; !ok || caller == "" || operations == "" || twice {
			return nil, fmt.Errorf("mtls: allow-list entry %q must be caller=Operation,Operation with a unique caller", entry)
		}
		allow[caller] = strings.Split(operations, ",")
	}
	return allow, nil
}

// Handler refuses a request whose caller is not on the list for the
// operation, with the Connect code permission_denied. It must run behind a
// listener of Files.Server: a request without a verified certificate is
// refused too.
func (a Allow) Handler(next http.Handler) http.Handler {
	errs := connect.NewErrorWriter()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, operation := Caller(r), path.Base(r.URL.Path)
		if caller == "" {
			_ = errs.Write(w, r, connect.NewError(connect.CodeUnauthenticated, errors.New("no client certificate")))
			return
		}
		if allowed := a[caller]; !slices.Contains(allowed, operation) && !slices.Contains(allowed, "*") {
			_ = errs.Write(w, r, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("caller %q may not call %s", caller, operation)))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Caller is the name in the verified certificate of a request's caller, or
// "" if it presented none.
func Caller(r *http.Request) string {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
		return ""
	}
	return r.TLS.VerifiedChains[0][0].Subject.CommonName
}

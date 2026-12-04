package mtls

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseAllow(t *testing.T) {
	allow, err := ParseAllow("core=Open,Post;ops=*")
	if err != nil || len(allow) != 2 || len(allow["core"]) != 2 || allow["core"][1] != "Post" || allow["ops"][0] != "*" {
		t.Errorf("allow %v, error %v", allow, err)
	}
	for _, bad := range []string{"", "core", "core=", "=Open", "core=Open;core=Post", "core=Open;"} {
		if allow, err := ParseAllow(bad); err == nil {
			t.Errorf("%q: accepted as %v", bad, allow)
		}
	}
	if f, err := Optional("", "", ""); f != nil || err != nil {
		t.Errorf("no files: %v, %v", f, err)
	}
	if f, err := Optional("ca", "cert", ""); f != nil || err == nil {
		t.Errorf("two of three files: %v, %v", f, err)
	}
}

// A server of Files.Server behind Allow.Handler answers only a caller whose
// certificate is of its CA and whose name is on the list for the operation.
func TestAllow(t *testing.T) {
	dir, otherCA := t.TempDir(), t.TempDir()
	if err := WriteDevCA(dir, 24*time.Hour, "server", "core", "ops", "stranger"); err != nil {
		t.Fatal(err)
	}
	if err := WriteDevCA(otherCA, 24*time.Hour, "core"); err != nil {
		t.Fatal(err)
	}
	serverTLS, err := DevFiles(dir, "server").Server()
	if err != nil {
		t.Fatal(err)
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "served") })
	allow := Allow{"core": {"Post"}, "ops": {"*"}}
	srv := httptest.NewUnstartedServer(allow.Handler(ok))
	srv.TLS = serverTLS
	srv.StartTLS()
	defer srv.Close()

	// get calls an operation as name; "" presents no certificate.
	get := func(caDir, name, operation string) (int, string, error) {
		cfg, err := DevFiles(dir, "core").Client()
		if err != nil {
			t.Fatal(err)
		}
		cfg.Certificates = nil
		if name != "" {
			cert, err := tls.LoadX509KeyPair(DevFiles(caDir, name).Cert, DevFiles(caDir, name).Key)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Certificates = []tls.Certificate{cert}
		}
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}}
		resp, err := client.Post(srv.URL+"/pkg.Service/"+operation, "application/json", strings.NewReader("{}"))
		if err != nil {
			return 0, "", err
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body), nil
	}
	for _, c := range []struct {
		what, caDir, name, operation string
		status                       int // 0: the connection is refused
	}{
		{"a caller on the list", dir, "core", "Post", http.StatusOK},
		{"a caller with every operation", dir, "ops", "Close", http.StatusOK},
		{"no certificate", dir, "", "Post", 0},
		{"a certificate of another CA", otherCA, "core", "Post", 0},
		{"a caller that is not on the list", dir, "stranger", "Post", http.StatusForbidden},
		{"an operation that is not on the caller's list", dir, "core", "Close", http.StatusForbidden},
	} {
		status, body, err := get(c.caDir, c.name, c.operation)
		if status != c.status || (c.status == 0) != (err != nil) || (status == http.StatusOK) != (body == "served") ||
			(status == http.StatusForbidden && !strings.Contains(body, "permission_denied")) {
			t.Errorf("%s: status %d, body %q, error %v", c.what, status, body, err)
		}
	}

	// Behind a listener that asked for no certificate, nobody is served.
	plain := httptest.NewServer(allow.Handler(ok))
	defer plain.Close()
	resp, err := http.Post(plain.URL+"/pkg.Service/Post", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("without TLS: status %d", resp.StatusCode)
	}
}

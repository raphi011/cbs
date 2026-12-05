// Command stack-init sets up the stack of compose.yaml (profile "stack"),
// where the services are containers and no shell is at hand. It runs the
// service binaries of its image as devstack runs them on the host, with the
// environment Compose gives it. What it makes is kept in the directory of
// the stack's volume, so a second `up` makes nothing again.
//
//	stack-init prepare    the dev CA with a certificate per service, the
//	                      Ledger's root key and the key that wraps the endpoints' signing keys,
//	                      then the migrations of the three databases
//	stack-init synthetic  a tenant with its reference data and staff, an
//	                      account and an endpoint for the synthetic-tenant
//	                      check; then it becomes `gateway synthetic`
package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/raphi011/cbs/devstack"
	"github.com/raphi011/cbs/platform/mtls"
)

const (
	dir = "/run/cbs"
	// The listeners of compose.yaml.
	ledgerAddr, coreAddr = "127.0.0.1:8080", "127.0.0.1:8081"
)

func main() {
	var err error
	switch strings.Join(os.Args[1:], " ") {
	case "prepare":
		err = prepare()
	case "synthetic":
		err = synthetic()
	default:
		err = errors.New("usage: stack-init prepare|synthetic")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "stack-init:", err)
		os.Exit(1)
	}
}

// run runs a binary of the image and returns what it printed.
func run(binary string, args ...string) (string, error) {
	c := exec.Command("/"+binary, args...)
	c.Stderr = os.Stderr
	out, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", binary, strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// once returns what the file of that name in the volume holds; if there is
// none, what make returns, which it writes there.
func once(name string, make func() (string, error)) (string, error) {
	file := filepath.Join(dir, name)
	held, err := os.ReadFile(file)
	if err == nil {
		return string(held), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	made, err := make()
	if err != nil {
		return "", err
	}
	return made, os.WriteFile(file, []byte(made), 0o600)
}

func prepare() error {
	if _, err := once("ca.created", func() (string, error) {
		// The stack lives as long as its volume; `make down` removes both.
		return "", mtls.WriteDevCA(dir, 90*24*time.Hour, "ledger", "core", "gateway", "synthetic")
	}); err != nil {
		return err
	}
	for _, name := range []string{"root.key", "wrapping.key"} {
		if _, err := once(name, func() (string, error) {
			seed := make([]byte, 32)
			_, _ = rand.Read(seed) // never fails
			return hex.EncodeToString(seed), nil
		}); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "roots"), 0o700); err != nil {
		return err
	}
	for _, binary := range []string{"ledger", "core", "gateway"} {
		if _, err := run(binary, "maintain"); err != nil {
			return err
		}
	}
	return nil
}

func listening(addr string) error {
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			return conn.Close()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("nothing listens on %s: %w", addr, err)
		}
	}
}

func synthetic() error {
	if err := listening(ledgerAddr); err != nil {
		return err
	}
	tenant, err := once("tenant", func() (string, error) { return run("ledger", "admin", "create-tenant") })
	if err != nil {
		return err
	}
	// Both leave a tenant that has them as it is.
	if _, err := run("core", "admin", "bootstrap-tenant", tenant); err != nil {
		return fmt.Errorf("%w (a volume from before the databases were made new? `make down`)", err)
	}
	tokens := map[string]string{}
	for email, role := range map[string]string{devstack.Maker: "maker", devstack.Checker: "checker"} {
		token, subject, err := devstack.Token(email)
		if err != nil {
			return err
		}
		if _, err := run("core", "admin", "set-staff-role", tenant, subject, role); err != nil {
			return err
		}
		tokens[role] = token
	}
	if err := listening(coreAddr); err != nil {
		return err
	}
	account, err := once("synthetic.account", func() (string, error) {
		account, err := devstack.OpenAccount(coreAddr, tokens["maker"], tokens["checker"], "synthetic", "synthetic")
		accountID, _ := account["accountId"].(string)
		return accountID, err
	})
	if err != nil {
		return err
	}
	printed, err := once("synthetic.endpoint", func() (string, error) {
		return run("gateway", "admin", "add-endpoint", "-allow-private-endpoints", tenant, "http://"+devstack.SyntheticAddr+"/")
	})
	if err != nil {
		return err
	}
	// The endpoint's own key signs what the check receives.
	_, _, key, err := devstack.EndpointFields(printed)
	if err != nil {
		return err
	}
	// The first round's events are published only if the relay reads by then.
	if err := devstack.WaitRelay(os.Getenv("GATEWAY_LEDGER_RELAY_DSN"), os.Getenv("GATEWAY_CORE_RELAY_DSN"), os.Getenv("GATEWAY_RELAY_DSN")); err != nil {
		return err
	}
	return syscall.Exec("/gateway", []string{"gateway", "synthetic", "-addr", devstack.SyntheticAddr, "-tenant", tenant, "-account", account, "-webhook-key", key}, os.Environ())
}

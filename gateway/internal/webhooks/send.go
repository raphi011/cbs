package webhooks

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/signing"
)

// The request of a delivery: POST, the event as the JSON form of
// cbs.events.v1.Event, and these headers. The signature is Ed25519 over
// "<Webhook-Id>.<Webhook-Timestamp>.<body>", in base64 after "v1a,". An
// answer with a 2xx status confirms the event; any other, a redirect too,
// is a failed attempt. An attempt that is repeated has the same id and a
// new timestamp: a receiver deduplicates by the id. Each endpoint has a key
// of its own; AddEndpoint and ListEndpoints give its public half.
const (
	HeaderID        = "Webhook-Id"        // the event id
	HeaderTimestamp = "Webhook-Timestamp" // of the attempt, in seconds since the Unix epoch
	HeaderSignature = "Webhook-Signature"
	HeaderKeyID     = "Webhook-Key-Id" // of the signing key, as signing.KeySigner.KeyID
	signatureScheme = "v1a,"
)

// ErrURL says that an address is not the URL of an endpoint.
var ErrURL = errors.New("webhooks: not the URL of an endpoint")

// ErrTarget says that an endpoint is not https at a public address.
var ErrTarget = errors.New("webhooks: an endpoint must be https at a public address")

// notPublic are the addresses that netip does not call private, loopback or
// link-local, and that still are not hosts on the internet.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("240.0.0.0/4"),
	// IPv4 inside IPv6, by a translator or a tunnel.
	netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("2001::/32"),
}

func public(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// checkURL is the rule at registration and before every attempt. The
// address is checked when the connection is made, in the dialer.
func checkURL(raw string, allowPrivate bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("%w: %q", ErrURL, raw)
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !allowPrivate) {
		return ErrTarget
	}
	return nil
}

type sender struct {
	clock        clock.Clock
	allowPrivate bool
	client       *http.Client
}

func newSender(c clock.Clock, timeout time.Duration, allowPrivate bool) *sender {
	dialer := &net.Dialer{
		Timeout: timeout,
		// The address the connection is made to, after the name is resolved:
		// a name cannot point somewhere else between a check and the use.
		Control: func(_, address string, _ syscall.RawConn) error {
			if allowPrivate {
				return nil
			}
			if ap, err := netip.ParseAddrPort(address); err != nil || !public(ap.Addr()) {
				return ErrTarget
			}
			return nil
		},
	}
	return &sender{clock: c, allowPrivate: allowPrivate, client: &http.Client{
		Timeout: timeout,
		// No proxy from the environment: the dialer would check the proxy's address.
		Transport: &http.Transport{DialContext: dialer.DialContext, TLSHandshakeTimeout: timeout, ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 4, IdleConnTimeout: time.Minute},
		// A redirect is not followed: its status is the answer.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// send makes one attempt, signed with the endpoint's key. The error is what
// staff read on a parked stream.
func (s *sender) send(ctx context.Context, signer signing.Signer, endpoint string, eventID id.ID, event []byte) error {
	if err := checkURL(endpoint, s.allowPrivate); err != nil {
		return err
	}
	var e eventsv1.Event
	if err := proto.Unmarshal(event, &e); err != nil {
		return fmt.Errorf("webhooks: the stored event: %w", err)
	}
	body, err := protojson.Marshal(&e)
	if err != nil {
		return err
	}
	timestamp := strconv.FormatInt(s.clock.Now().Unix(), 10)
	signature, keyID, err := signer.Sign(ctx, signed(eventID.String(), timestamp, body))
	if err != nil {
		return fmt.Errorf("webhooks: sign: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "cbs-gateway")
	req.Header.Set(HeaderID, eventID.String())
	req.Header.Set(HeaderTimestamp, timestamp)
	req.Header.Set(HeaderSignature, signatureScheme+base64.StdEncoding.EncodeToString(signature))
	req.Header.Set(HeaderKeyID, keyID)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	// Read, so the connection is used again; the answer's content is not.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("webhooks: the endpoint answered %d", resp.StatusCode)
	}
	return nil
}

func signed(eventID, timestamp string, body []byte) []byte {
	return append([]byte(eventID+"."+timestamp+"."), body...)
}

// Verify is the receiver's check of a delivery's signature. A receiver also
// refuses a timestamp that is too old, and looks the key up by its id.
func Verify(key ed25519.PublicKey, h http.Header, body []byte) error {
	encoded, ok := strings.CutPrefix(h.Get(HeaderSignature), signatureScheme)
	signature, err := base64.StdEncoding.DecodeString(encoded)
	if !ok || err != nil || h.Get(HeaderID) == "" || h.Get(HeaderTimestamp) == "" {
		return errors.New("webhooks: not a signed delivery")
	}
	if !ed25519.Verify(key, signed(h.Get(HeaderID), h.Get(HeaderTimestamp), body), signature) {
		return errors.New("webhooks: the signature does not verify")
	}
	return nil
}

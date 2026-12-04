package synthetic

import (
	"bytes"
	"context"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	"github.com/raphi011/cbs/gateway/internal/coreclient"
	"github.com/raphi011/cbs/gateway/internal/webhooks"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/signing"
	"github.com/raphi011/cbs/platform/tenant"
)

// core is Core for the check: it books nothing, and has the platform send
// the event of each transaction to the check's endpoint, as deliver says.
type core struct {
	corev1connect.UnimplementedCoreServiceHandler
	t        *testing.T
	tenantID id.ID
	endpoint string
	reject   string
	deliver  func(transactionID string) (signer signing.KeySigner, at time.Time, send bool)
	posted   []string // type codes, in order
}

func (c *core) PostTransaction(_ context.Context, req *connect.Request[corev1.PostTransactionRequest]) (*connect.Response[corev1.PostTransactionResponse], error) {
	if got := req.Header().Get(tenant.Header); got != c.tenantID.String() || req.Msg.AccountId != "account-1" || req.Msg.Amount != "7" || req.Msg.Meta.GetIdempotencyKey() == "" {
		c.t.Errorf("PostTransaction for tenant %q: %v", got, req.Msg)
	}
	c.posted = append(c.posted, req.Msg.TypeCode)
	if c.reject != "" {
		return connect.NewResponse(&corev1.PostTransactionResponse{RejectionReason: c.reject}), nil
	}
	transactionID := id.New(clock.System{}).String()
	if signer, at, send := c.deliver(transactionID); send {
		// The delivery as gateway/internal/webhooks documents it.
		body, _ := protojson.Marshal(&eventsv1.Event{Payload: &eventsv1.Event_TransactionPosted{TransactionPosted: &eventsv1.TransactionPosted{
			Transaction: &eventsv1.Transaction{TransactionId: transactionID},
		}}})
		eventID, timestamp := id.New(clock.System{}).String(), strconv.FormatInt(at.Unix(), 10)
		signature, _, _ := signer.Sign(context.Background(), append([]byte(eventID+"."+timestamp+"."), body...))
		delivery, _ := http.NewRequest(http.MethodPost, c.endpoint, bytes.NewReader(body))
		delivery.Header.Set(webhooks.HeaderID, eventID)
		delivery.Header.Set(webhooks.HeaderTimestamp, timestamp)
		delivery.Header.Set(webhooks.HeaderSignature, "v1a,"+base64.StdEncoding.EncodeToString(signature))
		resp, err := http.DefaultClient.Do(delivery)
		if err != nil {
			c.t.Errorf("deliver: %v", err)
		} else {
			_ = resp.Body.Close()
		}
	}
	return connect.NewResponse(&corev1.PostTransactionResponse{TransactionId: transactionID}), nil
}

func TestRound(t *testing.T) {
	seed := func(b byte) signing.KeySigner {
		s, err := signing.NewKeySigner(bytes.Repeat([]byte{b}, 32))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	platform, other := seed(1), seed(2)
	now := time.Now()
	for name, tc := range map[string]struct {
		reject  string
		deliver func(string) (signing.KeySigner, time.Time, bool)
		want    string   // in the error; empty: the round passes
		posted  []string // of a round that fails
	}{
		"both events arrive":      {deliver: func(string) (signing.KeySigner, time.Time, bool) { return platform, now, true }},
		"no event":                {deliver: func(string) (signing.KeySigner, time.Time, bool) { return platform, now, false }, want: "1 of 1 rounds failed", posted: []string{"DEPOSIT"}},
		"signed by another key":   {deliver: func(string) (signing.KeySigner, time.Time, bool) { return other, now, true }, want: "1 of 1 rounds failed", posted: []string{"DEPOSIT"}},
		"a delivery of yesterday": {deliver: func(string) (signing.KeySigner, time.Time, bool) { return platform, now.Add(-24 * time.Hour), true }, want: "1 of 1 rounds failed", posted: []string{"DEPOSIT"}},
		"rejected":                {reject: "account_not_active", want: "1 of 1 rounds failed", posted: []string{"DEPOSIT"}},
	} {
		t.Run(name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := listener.Addr().String()
			_ = listener.Close()
			stub := &core{t: t, tenantID: id.New(clock.System{}), endpoint: "http://" + addr, reject: tc.reject, deliver: tc.deliver}
			mux := http.NewServeMux()
			mux.Handle(corev1connect.NewCoreServiceHandler(stub))
			server := httptest.NewServer(mux)
			defer server.Close()

			err = Run(t.Context(), Config{
				Addr: addr, Core: coreclient.New(server.Client(), server.URL), TenantID: stub.tenantID, AccountID: "account-1", Amount: "7",
				Key: platform.Public(), Clock: clock.System{}, Interval: time.Hour, Timeout: 300 * time.Millisecond, Rounds: 1,
			})
			if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("Run: %v, want %q", err, tc.want)
			}
			want := tc.posted
			if tc.want == "" {
				want = typeCodes
			}
			if !slices.Equal(stub.posted, want) {
				t.Fatalf("posted %v, want %v", stub.posted, want)
			}
		})
	}
}

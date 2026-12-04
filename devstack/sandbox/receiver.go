package sandbox

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// maxDeliveries is how many deliveries the receiver keeps.
const maxDeliveries = 100

// delivery is a request the receiver got.
type delivery struct {
	At            time.Time
	Answered      int // the status the receiver answered with
	ID, Timestamp string
	KeyID, Type   string
	Verified      bool // the signature is the platform key's over this body
	Body          string
}

// receive is the tenant's endpoint: it keeps what it got and answers 204,
// or 503 while it is down, which the sender retries and in the end parks.
func (s *sandbox) receive(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	d := delivery{
		At: s.cfg.Clock.Now(), ID: r.Header.Get("Webhook-Id"), Timestamp: r.Header.Get("Webhook-Timestamp"),
		KeyID: r.Header.Get("Webhook-Key-Id"), Body: string(body),
	}
	d.Verified = d.KeyID == s.cfg.KeyID && verify(s.cfg.PublicKey, r.Header, body)
	var event struct{ Type string }
	_ = json.Unmarshal(body, &event)
	d.Type = event.Type
	s.recvMu.Lock()
	d.Answered = http.StatusNoContent
	if s.down {
		d.Answered = http.StatusServiceUnavailable
	}
	s.deliveries = append(s.deliveries, d)
	if len(s.deliveries) > maxDeliveries {
		s.deliveries = s.deliveries[len(s.deliveries)-maxDeliveries:]
	}
	s.recvMu.Unlock()
	w.WriteHeader(d.Answered)
}

// verify is a receiver's check, from the contract alone: Ed25519 over
// "<Webhook-Id>.<Webhook-Timestamp>.<body>", in base64 after "v1a,".
func verify(key ed25519.PublicKey, h http.Header, body []byte) bool {
	encoded, ok := strings.CutPrefix(h.Get("Webhook-Signature"), "v1a,")
	signature, err := base64.StdEncoding.DecodeString(encoded)
	signed := bytes.Join([][]byte{[]byte(h.Get("Webhook-Id")), []byte(h.Get("Webhook-Timestamp")), body}, []byte("."))
	return ok && err == nil && ed25519.Verify(key, signed, signature)
}

func (s *sandbox) receiverState(r *http.Request) (outcome, error) {
	s.recvMu.Lock()
	defer s.recvMu.Unlock()
	switch r.PathValue("state") {
	case "down":
		s.down = true
		return outcome{Text: "The receiver answers 503: the sender retries after 5, 10 and 20 seconds, then parks the event and holds back the later ones of its stream."}, nil
	case "up":
		s.down = false
		return outcome{Text: "The receiver answers 204 again. A parked stream waits for a replay."}, nil
	}
	return outcome{}, errors.New("no such state: " + r.PathValue("state"))
}

// parkedStream is a line of `gateway admin parked`.
type parkedStream struct {
	EndpointID, StreamKey, EventID, EventType string
	Attempts, Waiting                         string
	ReceivedAt, LastError                     string
}

var parkedLine = regexp.MustCompile(`^endpoint=(\S+) stream=(\S+) event=(\S+) type=(\S+) attempts=(\d+) waiting=(\d+) received=(\S+) error=(".*")$`)

// parked asks the Gateway for the tenant's parked streams.
func (s *sandbox) parked() ([]parkedStream, error) {
	out, err := s.cfg.Admin("parked", s.cfg.TenantID)
	if err != nil {
		return nil, err
	}
	var parked []parkedStream
	for line := range strings.Lines(out) {
		m := parkedLine.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			return parked, errors.New("gateway admin parked printed a line it should not: " + line)
		}
		lastError, err := strconv.Unquote(m[8])
		if err != nil {
			lastError = m[8]
		}
		parked = append(parked, parkedStream{m[1], m[2], m[3], m[4], m[5], m[6], m[7], lastError})
	}
	return parked, nil
}

func (s *sandbox) replay(r *http.Request) (outcome, error) {
	stream := field(r, "stream_key")
	if _, err := s.cfg.Admin("replay", s.cfg.TenantID, field(r, "endpoint_id"), stream); err != nil {
		return outcome{}, errors.New("replay: " + err.Error())
	}
	return outcome{Text: "Stream " + stream + " is sent again from the event that failed."}, nil
}

// webhooksView is what the page shows of the receiver and the parked streams.
type webhooksView struct {
	Down       bool
	Deliveries []delivery // newest first
	Parked     []parkedStream
	ParkedErr  error
}

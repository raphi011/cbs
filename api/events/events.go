// Package events is what the publishers of cbs.events.v1 share besides the
// generated messages: the catalogue names of the payloads.
package events

import (
	"regexp"

	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
)

// SchemaVersion is the version of the event contract the publishers write.
const SchemaVersion = 1

// Types are the catalogue names of the payloads, by their field in the
// envelope's oneof.
var Types = map[string]string{
	"account_opened":               "account.opened",
	"account_activated":            "account.activated",
	"account_blocked":              "account.blocked",
	"account_unblocked":            "account.unblocked",
	"account_closure_started":      "account.closure_started",
	"account_closed":               "account.closed",
	"account_party_role_changed":   "account.party_role_changed",
	"account_signing_rule_changed": "account.signing_rule_changed",
	"limit_changed":                "limit.changed",
	"fee_charged":                  "fee.charged",
	"fee_waived":                   "fee.waived",
	"business_day_closed":          "business_day.closed",
	"command_intent_stuck":         "command.intent_stuck",
	"account_identifier_assigned":  "account.identifier_assigned",
	"account_identifier_retired":   "account.identifier_retired",
	"asset_added":                  "asset.added",
	"asset_status_changed":         "asset.status_changed",
	"suspense_item_opened":         "suspense.item_opened",
	"suspense_item_cleared":        "suspense.item_cleared",
	"screening_decision_recorded":  "screening.decision_recorded",
	"transaction_posted":           "transaction.posted",
	"transaction_reversed":         "transaction.reversed",
	"transaction_rejected":         "transaction.rejected",
	"balance_changed":              "balance.changed",
	"hold_created":                 "hold.created",
	"hold_adjusted":                "hold.adjusted",
	"hold_captured":                "hold.captured",
	"hold_released":                "hold.released",
	"hold_expired":                 "hold.expired",
	"payment_received":             "payment.received",
	"payment_returned":             "payment.returned",
}

// TypeOf returns the catalogue name of the payload that is set, or "" if
// none is.
func TypeOf(e *eventsv1.Event) string {
	set := e.ProtoReflect().WhichOneof(e.ProtoReflect().Descriptor().Oneofs().ByName("payload"))
	if set == nil {
		return ""
	}
	return Types[string(set.Name())]
}

var traceparent = regexp.MustCompile(`^[0-9a-f]{2}-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$`)

// Traceparent returns header if it is a W3C trace context header, and ""
// otherwise. A request's header is the caller's text: anything else does not
// reach the public contract.
func Traceparent(header string) string {
	if !traceparent.MatchString(header) {
		return ""
	}
	return header
}

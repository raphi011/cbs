package events

import (
	"testing"

	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
)

// Every payload of the envelope has a catalogue name, and no two share one.
func TestTypes(t *testing.T) {
	fields := (&eventsv1.Event{}).ProtoReflect().Descriptor().Oneofs().ByName("payload").Fields()
	seen := map[string]bool{}
	for i := range fields.Len() {
		name := Types[string(fields.Get(i).Name())]
		if name == "" || seen[name] {
			t.Errorf("payload %s has the type %q", fields.Get(i).Name(), name)
		}
		seen[name] = true
	}
	if len(Types) != fields.Len() {
		t.Errorf("%d types for %d payloads", len(Types), fields.Len())
	}
	if got := TypeOf(&eventsv1.Event{}); got != "" {
		t.Errorf("an event without a payload has the type %q", got)
	}
	if got := TypeOf(&eventsv1.Event{Payload: &eventsv1.Event_BusinessDayClosed{}}); got != "business_day.closed" {
		t.Errorf("business_day_closed has the type %q", got)
	}
}

func TestTraceparent(t *testing.T) {
	const valid = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	if Traceparent(valid) != valid || Traceparent("x"+valid) != "" || Traceparent("someone's text") != "" {
		t.Error("only a W3C trace context header passes")
	}
}

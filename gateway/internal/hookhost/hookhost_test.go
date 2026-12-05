package hookhost

import (
	"context"
	"errors"
	"testing"

	portsv1 "github.com/raphi011/cbs/api/gen/cbs/ports/v1"
	"github.com/raphi011/cbs/platform/id"
)

func TestFirst(t *testing.T) {
	asked := 0
	answer := func(v portsv1.Verdict, reference string, err error) Hook {
		return func(context.Context, id.ID, *portsv1.PreCommitRequest) (*portsv1.PreCommitResponse, error) {
			asked++
			return &portsv1.PreCommitResponse{Verdict: v, Reference: reference}, err
		}
	}
	allow, veto := portsv1.Verdict_VERDICT_ALLOW, portsv1.Verdict_VERDICT_VETO
	for name, c := range map[string]struct {
		hooks     []Hook
		verdict   portsv1.Verdict
		reference string
		asked     int
		failed    bool
	}{
		"all allow: the last one's answer": {[]Hook{answer(allow, "a", nil), answer(allow, "b", nil)}, allow, "b", 2, false},
		"the first veto ends it":           {[]Hook{answer(veto, "a", nil), answer(allow, "b", nil)}, veto, "a", 1, false},
		"a later veto":                     {[]Hook{answer(allow, "a", nil), answer(veto, "b", nil)}, veto, "b", 2, false},
		"a hook that fails is no answer":   {[]Hook{answer(allow, "a", errors.New("down")), answer(allow, "b", nil)}, allow, "a", 1, true},
	} {
		asked = 0
		resp, err := First(c.hooks...)(context.Background(), id.ID{}, &portsv1.PreCommitRequest{})
		if (err != nil) != c.failed || asked != c.asked || resp.GetVerdict() != c.verdict || resp.GetReference() != c.reference {
			t.Errorf("%s: %v, %v, asked %d", name, resp, err, asked)
		}
	}
}

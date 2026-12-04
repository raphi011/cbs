package hooks

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"

	portsv1 "github.com/raphi011/cbs/api/gen/cbs/ports/v1"
)

type answers struct {
	resp *portsv1.PreCommitResponse
	err  error
}

func (a answers) PreCommit(context.Context, *connect.Request[portsv1.PreCommitRequest]) (*connect.Response[portsv1.PreCommitResponse], error) {
	if a.err != nil {
		return nil, a.err
	}
	return connect.NewResponse(a.resp), nil
}

// Only a verdict is the hook's decision: everything else is the policy's.
func TestAsk(t *testing.T) {
	long := strings.Repeat("é", 200) // 400 bytes
	for name, c := range map[string]struct {
		hook    *answers
		mode    string
		outcome string
		reason  string
		ref     string
	}{
		"allow":                    {&answers{resp: &portsv1.PreCommitResponse{Verdict: portsv1.Verdict_VERDICT_ALLOW, Reference: "R"}}, FailClosed, Allowed, "", "R"},
		"veto":                     {&answers{resp: &portsv1.PreCommitResponse{Verdict: portsv1.Verdict_VERDICT_VETO, Reason: "match", Reference: "R"}}, FailOpen, Vetoed, "match", "R"},
		"a long reason with a NUL": {&answers{resp: &portsv1.PreCommitResponse{Verdict: portsv1.Verdict_VERDICT_VETO, Reason: "\x00" + long}}, FailOpen, Vetoed, strings.Repeat("é", 127), ""},
		"no verdict, fail-closed":  {&answers{resp: &portsv1.PreCommitResponse{Reason: "match"}}, FailClosed, FailedClosed, "the hook answered without a verdict", ""},
		"no verdict, fail-open":    {&answers{resp: &portsv1.PreCommitResponse{}}, FailOpen, FailedOpen, "the hook answered without a verdict", ""},
		"an error, fail-closed":    {&answers{err: errors.New("down")}, FailClosed, FailedClosed, "down", ""},
		"an error, fail-open":      {&answers{err: errors.New("down")}, FailOpen, FailedOpen, "down", ""},
		"no host, fail-closed":     {nil, FailClosed, FailedClosed, "no hook host is configured", ""},
		"no host, fail-open":       {nil, FailOpen, FailedOpen, "no hook host is configured", ""},
	} {
		policy := Policy{Mode: c.mode, TimeoutMs: 1000}
		var outcome, reason, ref string
		if c.hook == nil {
			outcome, reason, ref = Ask(context.Background(), nil, policy, &portsv1.PreCommitRequest{})
		} else {
			outcome, reason, ref = Ask(context.Background(), c.hook, policy, &portsv1.PreCommitRequest{})
		}
		if outcome != c.outcome || reason != c.reason || ref != c.ref {
			t.Errorf("%s: %s, %q, %q; want %s, %q, %q", name, outcome, reason, ref, c.outcome, c.reason, c.ref)
		}
	}
}

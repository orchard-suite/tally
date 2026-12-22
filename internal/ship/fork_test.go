package ship

import (
	"strings"
	"testing"
)

// A forked conversation begins with copies of its parent's lines, each
// marked forkedFrom. Only the fork's own lines are its work, so a fork read
// first, or read by another process than its parent, never counts the
// parent's replies or prompts again.
func TestAForkCountsOnlyItsOwnLines(t *testing.T) {
	const fork = `{"type":"user","forkedFrom":{"sessionId":"p","messageUuid":"u1"},"uuid":"u1","timestamp":"2026-11-15T10:00:00Z","message":{"role":"user","content":"hello"}}
{"type":"assistant","forkedFrom":{"sessionId":"p","messageUuid":"a1"},"uuid":"a1","requestId":"r1","timestamp":"2026-11-15T10:00:05Z","message":{"id":"m1","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":10,"output_tokens":20}}}
{"type":"user","uuid":"u2","timestamp":"2026-11-15T10:05:00Z","message":{"role":"user","content":"and then"}}
{"type":"assistant","uuid":"a2","requestId":"r2","timestamp":"2026-11-15T10:05:05Z","message":{"id":"m2","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":3,"output_tokens":4}}}
`
	c := NewConv()
	if _, err := Read(strings.NewReader(fork), c, &Info{}, claimOnce()); err != nil {
		t.Fatal(err)
	}
	var requests, output int64
	for _, b := range c.Buckets {
		requests += b.Requests
		output += b.Output
	}
	if requests != 1 || output != 4 {
		t.Errorf("requests %d, output %d; want only the fork's own reply (1, 4)", requests, output)
	}
	var prompts int64
	for _, tn := range c.Turns {
		prompts += tn.Prompts
	}
	if prompts != 1 {
		t.Errorf("prompts %d; want only the fork's own", prompts)
	}
}

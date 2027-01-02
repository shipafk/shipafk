package daemon

import (
	"encoding/json"
	"testing"
)

func TestF41_anAgentGetsNoSessionThatAsksLess(t *testing.T) {
	for _, c := range []struct {
		method, params string
		refused        bool
	}{
		{"approval.decide", `{}`, true},
		{"session.configure", `{}`, true},
		{"session.start", `{"permission_mode":"auto"}`, true},
		{"session.start", `{"Permission_Mode":"auto"}`, true},
		{"session.start", `not JSON`, true},
		{"session.start", `{"permission_mode":"plan"}`, false},
		{"session.start", `{"permission_mode":null}`, false},
		{"session.list", `{"permission_mode":"auto"}`, false},
	} {
		if got := byAgentRefused(c.method, json.RawMessage(c.params)); got != c.refused {
			t.Errorf("%s %s: refused %v, want %v", c.method, c.params, got, c.refused)
		}
	}
}

package mcpbridge

import (
	"testing"
	"time"
)

// TestDefaultPolicy 锁定生产策略数值：改行为必须同时改这里。
func TestDefaultPolicy(t *testing.T) {
	p := DefaultPolicy()
	if len(p.ConnectTimeouts) != 2 {
		t.Fatalf("ConnectTimeouts 长度 = %d, want 2", len(p.ConnectTimeouts))
	}
	if len(p.ControlTimeouts) != 2 {
		t.Fatalf("ControlTimeouts 长度 = %d, want 2", len(p.ControlTimeouts))
	}
	cases := []struct {
		name string
		got  time.Duration
		want time.Duration
	}{
		{"ConnectTimeouts[0]", p.ConnectTimeouts[0], 10 * time.Second},
		{"ConnectTimeouts[1]", p.ConnectTimeouts[1], 20 * time.Second},
		{"ControlTimeouts[0]", p.ControlTimeouts[0], 10 * time.Second},
		{"ControlTimeouts[1]", p.ControlTimeouts[1], 20 * time.Second},
		{"ControlBudget", p.ControlBudget, 50 * time.Second},
		{"CallHardCap", p.CallHardCap, 110 * time.Second},
		{"CacheTTL", p.CacheTTL, 24 * time.Hour},
		{"RefreshAfter", p.RefreshAfter, time.Hour},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s = %s, want %s", tc.name, tc.got, tc.want)
		}
	}
}

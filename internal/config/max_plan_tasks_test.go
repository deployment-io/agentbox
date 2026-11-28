package config

import "testing"

func TestParsePositiveIntEnv(t *testing.T) {
	for _, tc := range []struct {
		val  string
		want int
	}{{"5", 5}, {" 3 ", 3}, {"", 0}, {"0", 0}, {"-2", 0}, {"five", 0}} {
		t.Setenv("AGENTBOX_MAX_PLAN_TASKS", tc.val)
		if got := parsePositiveIntEnv("AGENTBOX_MAX_PLAN_TASKS"); got != tc.want {
			t.Errorf("%q: got %d, want %d", tc.val, got, tc.want)
		}
	}
}

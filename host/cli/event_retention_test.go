package cli

import "testing"

func TestEventRetentionCommand(t *testing.T) {
	if commands["event-retention"] == nil {
		t.Fatal("missing event-retention")
	}
	// The help hides events:... without the dashboard.
	if plugin, ok := hostPluginForParent("event-retention"); ok {
		t.Errorf("it is a command of the plugin %s", plugin)
	}
	for in, want := range map[string]int{"0": 0, "90": 90, " 7 ": 7, "36500": 36500} {
		if got, err := parseRetentionDays(in); err != nil || got != want {
			t.Errorf("%q: %d, %v", in, got, err)
		}
	}
	for _, in := range []string{"-1", "36501", "90d", "1.5", "all"} {
		if got, err := parseRetentionDays(in); err == nil {
			t.Errorf("%q was taken as %d", in, got)
		}
	}
	if a, b := retentionText(0), retentionText(90); a != "events: all are kept" || b != "events: kept for 90 days" {
		t.Errorf("%q, %q", a, b)
	}
}

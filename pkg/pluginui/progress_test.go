package pluginui

import (
	"strings"
	"testing"
)

func TestProgressScript(t *testing.T) {
	for _, id := range []string{`abc");alert(1)`, `x"</script><script>pwned()</script>`, " shop "} {
		s := ProgressScript(id)
		if strings.Count(s, "</script>") != 1 || strings.Contains(s, `topic = "app:abc")`) || strings.Contains(s, `x"<`) {
			t.Errorf("the ID %q ends the script or the text: %s", id, s)
		}
		// A message has the names of instances, and comes from the engine.
		for _, bad := range []string{"innerHTML", "insertAdjacentHTML", "document.write"} {
			if strings.Contains(s, bad) {
				t.Errorf("a message can bring markup: %s", bad)
			}
		}
		if strings.Contains(s, "setInterval") || !strings.Contains(s, "FlynnLive.watch(topic, tick)") || !strings.Contains(s, "/api/live.js") {
			t.Error("the page must follow the live socket and not poll")
		}
	}
	if s := ProgressScript(" shop "); !strings.Contains(s, `topic = "app:shop/progress"`) {
		t.Error(s)
	}
}

package pluginapi

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// followServer answers the follow requests of a task with code and answer, and
// keeps the last one as "<method> <path> <body>".
func followServer(t *testing.T, code int, answer string) (base string, got *string) {
	t.Helper()
	setKey(t)
	got = new(string)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		*got = r.Method + " " + r.URL.Path + " " + string(raw)
		w.WriteHeader(code)
		io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, got
}

// --runtime of redis:follow, pg:follow and mysql:follow was dropped on the way,
// and the follower had the size of its leader (NEW-192).
func TestFollowSendsItsArguments(t *testing.T) {
	const answer = `{"env":{"FLYNN_REDIS":"redis-fern-11111"}}`
	for line, want := range map[string][2]string{
		"redis-kelp-20218 shop": {
			`{"app":"shop","auto_failover":false}`,
			"started streaming follower redis-fern-11111 of redis-kelp-20218 for shop\n"},
		"redis-kelp-20218 shop --auto-failover": {
			`{"app":"shop","auto_failover":true}`,
			"started streaming follower redis-fern-11111 of redis-kelp-20218 for shop\n"},
		"redis-kelp-20218 shop perf-l": {
			`{"app":"shop","runtime":"perf-l","auto_failover":false}`,
			"started streaming follower redis-fern-11111 of redis-kelp-20218 for shop with runtime perf-l\n"},
		"redis-kelp-20218 shop perf-l --auto-failover": {
			`{"app":"shop","runtime":"perf-l","auto_failover":true}`,
			"started streaming follower redis-fern-11111 of redis-kelp-20218 for shop with runtime perf-l\n"},
	} {
		base, got := followServer(t, http.StatusOK, answer)
		var out bytes.Buffer
		if err := Follow(strings.Fields(line), &out, nil, base+"/instances", "FLYNN_REDIS"); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		if req := "POST /instances/redis-kelp-20218/follow " + want[0]; *got != req {
			t.Errorf("%s: sent %q, want %q", line, *got, req)
		}
		if out.String() != want[1] {
			t.Errorf("%s: printed %q, want %q", line, out.String(), want[1])
		}
	}
}

// What the task does not know it refuses: an argument that it left out was a
// follower of the wrong size.
func TestFollowRefusesUnknownArguments(t *testing.T) {
	for line, want := range map[string]string{
		"":                                       "resource and an app",
		"redis-kelp-20218":                       "resource and an app",
		"redis-kelp-20218 shop --size":           `unknown argument "--size"`,
		"redis-kelp-20218 shop --runtime=perf-l": `unknown argument "--runtime=perf-l"`,
		"redis-kelp-20218 shop perf-l perf-m":    `unknown argument "perf-m"`,
		"redis-kelp-20218 shop perf-l --auto-failovers": `unknown argument "--auto-failovers"`,
	} {
		base, got := followServer(t, http.StatusOK, `{}`)
		err := Follow(strings.Fields(line), io.Discard, nil, base+"/instances", "FLYNN_REDIS")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %v, want %q", line, err, want)
		}
		if *got != "" {
			t.Errorf("%q: sent %q", line, *got)
		}
	}
	base, got := followServer(t, http.StatusOK, `{}`)
	if err := Follow([]string{" ", "shop"}, io.Discard, nil, base, "FLYNN_REDIS"); err == nil || *got != "" {
		t.Errorf("empty resource: error %v, sent %q", err, *got)
	}
}

// The API says why it refuses, and an answer without a name is no failure.
func TestFollowAnswers(t *testing.T) {
	base, _ := followServer(t, http.StatusBadRequest, `{"code":"validation_error","message":"redis is \"nope\""}`)
	err := Follow([]string{"redis-kelp-20218", "shop", "nope"}, io.Discard, nil, base, "FLYNN_REDIS")
	if err == nil || err.Error() != `follow 400 Bad Request: redis is "nope"` {
		t.Fatalf("refused: %v", err)
	}
	base, _ = followServer(t, http.StatusBadGateway, "no backend\n")
	err = Follow([]string{"redis-kelp-20218", "shop"}, io.Discard, nil, base, "FLYNN_REDIS")
	if err == nil || err.Error() != "follow 502 Bad Gateway: no backend" {
		t.Fatalf("proxy error: %v", err)
	}
	base, _ = followServer(t, http.StatusOK, `{"env":{}}`)
	var out bytes.Buffer
	if err := Follow([]string{"redis-kelp-20218", "shop"}, &out, nil, base, "FLYNN_REDIS"); err != nil || out.String() != "started streaming follower of redis-kelp-20218 for shop\n" {
		t.Fatalf("no name: %q %v", out.String(), err)
	}
}

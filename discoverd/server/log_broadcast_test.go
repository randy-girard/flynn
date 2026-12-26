package server

import (
	"fmt"
	"strings"
	"testing"

	"github.com/inconshreveable/log15"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
)

// The state of a sirenia database is its service metadata and is written every
// few seconds, so the log names only its size (NEW-152).
func TestLogBroadcastLeavesTheMetadataOut(t *testing.T) {
	var got string
	h := logger.GetHandler()
	defer logger.SetHandler(h)
	logger.SetHandler(log15.FuncHandler(func(r *log15.Record) error {
		got = fmt.Sprint(append([]interface{}{r.Msg}, r.Ctx...)...)
		return nil
	}))
	logBroadcast(&discoverd.Event{
		Service: "postgres", Kind: discoverd.EventKindServiceMeta,
		ServiceMeta: &discoverd.ServiceMeta{Index: 7, Data: []byte(`{"primary":"10.0.0.1"}`)},
	})
	if strings.Contains(got, "10.0.0.1") || !strings.Contains(got, "service_meta.size22") {
		t.Fatalf("logged %q", got)
	}
}

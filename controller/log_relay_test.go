package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
)

// CORE-44-F1: the client is gone, so nobody reads the chunks any more.
func TestRelayLogEndsWithoutAReader(t *testing.T) {
	running := func() bool {
		buf := make([]byte, 1<<20)
		return strings.Contains(string(buf[:runtime.Stack(buf, true)]), "controller.relayLog")
	}
	for name, body := range map[string]string{"the log ends": "", "the log goes on": "{}{}{}{}{}"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done, returned := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(returned)
				relayLog(ctx, done, make(chan *ct.SSELogChunk), strings.NewReader(body), log15.New())
			}()
			time.Sleep(50 * time.Millisecond)
			close(done)
			select {
			case <-returned:
			case <-time.After(time.Second):
				t.Fatal("the handler still waits")
			}
			// The handler ends its context.
			cancel()
			for end := time.Now().Add(time.Second); running(); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the decoder still waits")
				}
			}
		})
	}
}

// CORE-48-F1: the stream of the log aggregator stayed open after the client had gone, until
// the app wrote a line.
func TestAClosedLogOfAQuietAppIsReleased(t *testing.T) {
	released := make(chan struct{}, 1)
	aggregator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		released <- struct{}{}
	}))
	defer aggregator.Close()
	secrets := []string{"a-long-secret"}
	for name, filter := range map[string]func(io.ReadCloser) io.ReadCloser{
		"internal": filterInternalProcessLogs,
		"secrets":  func(r io.ReadCloser) io.ReadCloser { return redactLogSecrets(r, secrets) },
		"both":     func(r io.ReadCloser) io.ReadCloser { return redactLogSecrets(filterInternalProcessLogs(r), secrets) },
	} {
		res, err := http.Get(aggregator.URL)
		if err != nil {
			t.Fatal(err)
		}
		log := filter(res.Body)
		time.Sleep(20 * time.Millisecond) // the filter waits for a line
		if err := log.Close(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		select {
		case <-released:
		case <-time.After(time.Second):
			t.Errorf("%s: the log of the aggregator is still open", name)
			res.Body.Close()
			<-released
		}
	}
}

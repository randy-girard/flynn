package main

import (
	"context"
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

package shutdown

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
)

var h = newHandler()

type handler struct {
	active atomic.Value
	failed atomic.Bool
	mtx    sync.Mutex
	stack  []func()
}

func newHandler() *handler {
	h := &handler{}
	h.active.Store(false)
	go h.wait()
	return h
}

func IsActive() bool {
	return h.active.Load().(bool)
}

func BeforeExit(f func()) {
	h.mtx.Lock()
	h.stack = append(h.stack, f)
	h.mtx.Unlock()
}

// Fail makes an exit without an error end with the code 1. A function of BeforeExit calls it
// when it had to give up work that was not finished.
func Fail() { h.failed.Store(true) }

func Exit() {
	h.exit(nil, 0, recover())
}

func ExitWithCode(code int) {
	h.exit(nil, code, recover())
}

func Fatal(v ...interface{}) {
	h.exit(errors.New(fmt.Sprint(v...)), 1, recover())
}

func Fatalf(format string, v ...interface{}) {
	h.exit(errors.New(fmt.Sprintf(format, v...)), 1, recover())
}

func (h *handler) wait() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, os.Signal(syscall.SIGTERM))
	<-ch
	h.exit(nil, 0, nil)
}

func (h *handler) exit(err error, code int, serious interface{}) {
	h.mtx.Lock()
	h.active.Store(true)
	for i := len(h.stack) - 1; i >= 0; i-- {
		h.stack[i]()
	}
	if serious != nil {
		panic(serious)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
	}
	if code == 0 && h.failed.Load() {
		code = 1
	}
	os.Exit(code)
}

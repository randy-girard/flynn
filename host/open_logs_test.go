package main

import (
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/host/containerinit"
	"github.com/randy-girard/flynn/host/logmux"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/rpcplus"
	"github.com/randy-girard/flynn/pkg/rpcplus/fdrpc"
)

// fakeInit answers GetStreams as the init of a container does, with its three sockets.
type fakeInit struct{ streams atomic.Value }

func (f *fakeInit) GetStreams(_ struct{}, fds *[]fdrpc.FD) error {
	*fds = nil
	for _, fd := range f.streams.Load().([3]int) {
		*fds = append(*fds, fdrpc.FD{FD: fd})
	}
	return nil
}

// The rpc server is one per process, also with -count=2.
var servedInit = sync.OnceValues(func() (*fakeInit, error) {
	f := &fakeInit{}
	return f, rpcplus.RegisterName("ContainerInit", f)
})

// EDGE-61: after an update that failed, flynn-host reads the logs of its containers again. The
// init of one of them may never answer. The other jobs, and new ones, must not wait for it.
func TestOpenLogsDoesNotBlockNewJobs(t *testing.T) {
	old := openLogsTimeout
	openLogsTimeout = time.Second
	defer func() { openLogsTimeout = old }()

	socket := func() int {
		fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { syscall.Close(fds[0]); syscall.Close(fds[1]) })
		return fds[0]
	}
	init, err := servedInit()
	if err != nil {
		t.Fatal(err)
	}
	init.streams.Store([3]int{socket(), socket(), socket()})
	dir, err := os.MkdirTemp("", "e61") // a path of t.TempDir is too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	l := &LibcontainerBackend{
		LibcontainerConfig: &LibcontainerConfig{Logger: log15.New(), LogMux: logmux.New("host1", t.TempDir(), log15.New())},
		logStreams:         make(map[string]map[string]*logmux.LogStream),
		containers:         make(map[string]*Container),
	}
	container := func(id string, job host.ContainerConfig, serve func(*net.UnixConn)) {
		path := filepath.Join(dir, id)
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: path})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { listener.Close() })
		go func() {
			if conn, err := listener.AcceptUnix(); err == nil {
				serve(conn)
			}
		}()
		client, err := containerinit.NewClient(path)
		if err != nil {
			t.Fatal(err)
		}
		l.containers[id] = &Container{l: l, job: &host.Job{ID: id, Config: job}, Client: client, MuxConfig: &logmux.Config{JobID: id}}
	}
	answers := make(chan struct{})
	container("hangs", host.ContainerConfig{}, func(conn *net.UnixConn) { <-answers; fdrpc.ServeConn(conn) })
	container("gone", host.ContainerConfig{}, func(conn *net.UnixConn) { conn.Close() })
	container("good", host.ContainerConfig{}, func(conn *net.UnixConn) { fdrpc.ServeConn(conn) })
	container("without-logs", host.ContainerConfig{DisableLog: true}, func(conn *net.UnixConn) { fdrpc.ServeConn(conn) })
	follows := func(id string) bool {
		l.logStreamMtx.Lock()
		defer l.logStreamMtx.Unlock()
		return l.logStreams[id] != nil
	}
	eventually := func(what string, ok func() bool) {
		t.Helper()
		for start := time.Now(); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Since(start) > 5*time.Second {
				t.Fatal(what)
			}
		}
	}

	opened := make(chan error, 1)
	go func() { opened <- l.OpenLogs(nil) }()
	eventually("the logs of the container that answers are not followed", func() bool { return follows("good") })
	// A new job is registered under this lock: see Container.watch.
	eventually("a new job waits for the container that hangs", l.containersMtx.TryLock)
	l.containersMtx.Unlock()
	select {
	case err := <-opened:
		t.Fatalf("it returned before a new job could start, or did not wait for the others: %v", err)
	default:
	}
	select {
	case err := <-opened:
		// An error ends flynn-host: see Host.Update.
		if err != nil {
			t.Errorf("got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("it waits for the container that hangs")
	}
	for _, id := range []string{"hangs", "gone", "without-logs"} {
		if follows(id) {
			t.Errorf("it follows the logs of %q", id)
		}
	}
	close(answers)
	eventually("the logs of a container that answers late are lost", func() bool { return follows("hangs") })
}

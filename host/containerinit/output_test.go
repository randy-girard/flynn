//go:build linux

package containerinit

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/pkg/rpcplus"
	"github.com/randy-girard/flynn/pkg/rpcplus/fdrpc"
)

// outputRig is a job that writes to job, and the end that flynn-host reads. The job
// must be able to go on while host is false and nobody reads.
func outputRig(t *testing.T) (job, reader *os.File, host *atomic.Bool) {
	t.Helper()
	host = &atomic.Bool{}
	job, reader = outputRigOf(t, host.Load)
	return job, reader, host
}

func outputRigOf(t *testing.T, connected func() bool) (job, reader *os.File) {
	t.Helper()
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	sockR, err := forwardOutput(pipeR, "stdout", connected)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pipeW.Close(); sockR.Close() })
	return pipeW, sockR
}

// writes sends lines first..last and tells on the channel when the job is through.
func writes(job io.Writer, first, last int) <-chan error {
	done := make(chan error, 1)
	go func() {
		for i := first; i <= last; i++ {
			if _, err := fmt.Fprintf(job, "line %06d %s\n", i, strings.Repeat("x", 86)); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	return done
}

func within(t *testing.T, done <-chan error, limit time.Duration, what string) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(limit):
		t.Fatalf("%s: still waiting after %s", what, limit)
	}
}

var (
	wholeLine = regexp.MustCompile(`^line (\d{6}) x{86}$`)
	noteLine  = regexp.MustCompile(`^\[flynn: .* (\d+) bytes of output .*\]$`)
)

// NEW-219: with flynn-host down, a job blocked in write as soon as the socket was
// full. The leader of discoverd did, and the cluster took no writes.
func TestAJobRunsOnWithoutFlynnHost(t *testing.T) {
	job, reader, host := outputRig(t)
	const lines, size = 20000, 99 // 2 MB; the socket takes some 280 lines
	begin := time.Now()
	within(t, writes(job, 1, lines), 15*time.Second, "a job without flynn-host")
	if d := time.Since(begin); d < noHostWait {
		t.Errorf("output was dropped after %s; a flynn-host that restarts needs a moment", d)
	}

	host.Store(true)
	later := writes(job, lines+1, lines+100)
	got := make(chan []string)
	go func() {
		var all []string
		for s := bufio.NewScanner(reader); s.Scan(); {
			all = append(all, s.Text())
			if strings.HasPrefix(s.Text(), fmt.Sprintf("line %06d", lines+100)) {
				break
			}
		}
		got <- all
	}()
	within(t, later, 10*time.Second, "the job after flynn-host is back")
	var all []string
	select {
	case all = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("the last line never came")
	}

	notes, dropped, whole, bytesIn := 0, 0, 0, 0
	seen := map[string]bool{}
	for _, l := range all {
		if m := noteLine.FindStringSubmatch(l); m != nil {
			notes++
			fmt.Sscan(m[1], &dropped)
			continue
		}
		if m := wholeLine.FindStringSubmatch(l); m != nil {
			whole++
			seen[m[1]] = true
		}
		bytesIn += len(l) + 1
	}
	if notes != 1 {
		t.Errorf("%d notes about lost output, want 1", notes)
	}
	if !seen["000001"] || !seen["000100"] {
		t.Error("the output from before the socket was full is not there")
	}
	for i := lines + 2; i <= lines+100; i++ {
		if !seen[fmt.Sprintf("%06d", i)] {
			t.Fatalf("line %d was written after flynn-host was back and is not there", i)
		}
	}
	// What came and what the note says is what the job wrote. The note stands on a line
	// of its own, which adds at most a newline before it.
	if sum := bytesIn + dropped - (lines+100)*size; sum < 0 || sum > 1 {
		t.Errorf("%d bytes came and %d are noted as dropped, the job wrote %d", bytesIn, dropped, (lines+100)*size)
	}
}

// NEW-219: a flynn-host that connects and is gone again before it read anything, as one
// that crashes at each start.
func TestAJobRunsOnWhenFlynnHostDiesAgain(t *testing.T) {
	job, reader, host := outputRig(t)
	within(t, writes(job, 1, 5000), 15*time.Second, "without flynn-host")
	host.Store(true)
	within(t, writes(job, 5001, 5001), 5*time.Second, "with flynn-host")
	time.Sleep(200 * time.Millisecond) // the note about the lost output waits for room
	host.Store(false)
	within(t, writes(job, 5002, 10000), 20*time.Second, "after flynn-host died again")

	// The next one reads, and learns how much is lost: all but what it gets.
	host.Store(true)
	const total = 10001 * 99
	done := writes(job, 10001, 10001)
	got, notes, lost := 0, 0, 0
	in := bufio.NewScanner(reader)
	for in.Scan() {
		line := in.Text()
		if wholeLine.MatchString(line) {
			got += len(line) + 1
			if strings.HasPrefix(line, "line 010001") {
				break
			}
		} else if m := noteLine.FindStringSubmatch(line); m != nil {
			notes++
			fmt.Sscan(m[1], &lost)
		} else {
			got += len(line) // a line that was cut, or the start of a note
		}
	}
	within(t, done, 5*time.Second, "the last line")
	if notes != 1 || lost == 0 || got+lost > total+200 || got+lost < total-200 {
		t.Fatalf("%d notes, %d bytes read and %d reported as lost, of %d", notes, got, lost, total)
	}
}

func TestASlowFlynnHostLosesNothing(t *testing.T) {
	job, reader, host := outputRig(t)
	host.Store(true)
	const lines = 10000
	done := writes(job, 1, lines)
	select {
	case <-done:
		t.Fatal("the job did not wait for flynn-host, so output is lost")
	case <-time.After(noHostWait + time.Second):
	}
	in := bufio.NewReader(reader)
	for i := 1; i <= lines; i++ {
		l, err := in.ReadString('\n')
		if err != nil || !strings.HasPrefix(l, fmt.Sprintf("line %06d ", i)) || len(l) != 99 {
			t.Fatalf("line %d is %q (%v)", i, l, err)
		}
	}
	within(t, done, time.Second, "the job")
}

// NEW-235: the note comes also when the job ends while its output is dropped.
func TestTheEndSaysWhatWasLost(t *testing.T) {
	job, reader, _ := outputRig(t)
	const lines = 5000
	within(t, writes(job, 1, lines), 15*time.Second, "a job without flynn-host")
	job.Close()
	time.Sleep(200 * time.Millisecond)
	b, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	m := noteLine.FindStringSubmatch(all[len(all)-1])
	if m == nil {
		t.Fatalf("the last line is %q", all[len(all)-1])
	}
	lost := 0
	fmt.Sscan(m[1], &lost)
	if sum := len(b) - len(m[0]) - 1 + lost - lines*99; sum < 0 || sum > 1 {
		t.Errorf("%d bytes came and %d are noted as dropped, the job wrote %d", len(b), lost, lines*99)
	}
}

// A flynn-host that comes back while the job is quiet gets the first line after that.
func TestAQuietJobLosesNothingAfterFlynnHostIsBack(t *testing.T) {
	job, reader, host := outputRig(t)
	within(t, writes(job, 1, 5000), 15*time.Second, "a job without flynn-host")
	host.Store(true)
	got := make(chan string, 1)
	go func() {
		for s := bufio.NewScanner(reader); s.Scan(); {
			if strings.HasPrefix(s.Text(), "line 9") {
				got <- s.Text()
				return
			}
		}
	}()
	time.Sleep(300 * time.Millisecond)
	within(t, writes(job, 900000, 900000), time.Second, "one line")
	select {
	case l := <-got:
		if !wholeLine.MatchString(l) {
			t.Errorf("the line is %q", l)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the line never came")
	}
}

func TestOutputEndsWithTheJob(t *testing.T) {
	for _, connected := range []bool{true, false} {
		job, reader, host := outputRig(t)
		host.Store(connected)
		io.WriteString(job, "the last words")
		job.Close()
		got := make(chan []byte, 1)
		go func() { b, _ := io.ReadAll(reader); got <- b }()
		select {
		case b := <-got:
			if !bytes.Equal(b, []byte("the last words")) {
				t.Errorf("connected %v: got %q", connected, b)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("connected %v: the reader sees no end", connected)
		}
	}
}

// A job can end while its output is dropped, and flynn-host reads before it follows the
// state again.
func TestTheEndComesAlsoWithoutFlynnHost(t *testing.T) {
	job, reader, _ := outputRig(t)
	within(t, writes(job, 1, 5000), 15*time.Second, "a job without flynn-host")
	got := make(chan string)
	go func() {
		for s := bufio.NewScanner(reader); s.Scan(); {
			got <- s.Text()
		}
		close(got)
	}()
	first := <-got
	for end := time.After(300 * time.Millisecond); end != nil; {
		select {
		case <-got:
		case <-end:
			end = nil
		}
	}
	within(t, writes(job, 900000, 900000), time.Second, "one line")
	last := ""
	for last != "line 900000 "+strings.Repeat("x", 86) {
		select {
		case last = <-got:
		case <-time.After(5 * time.Second):
			t.Fatalf("the socket has room, and the line never came (first %q, last %q)", first, last)
		}
	}

	job, reader, _ = outputRig(t)
	within(t, writes(job, 1, 5000), 15*time.Second, "a job without flynn-host")
	job.Close()
	end := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, reader); end <- err }()
	within(t, end, 5*time.Second, "the end of the output")
}

// The rpc server is one per process.
var served = sync.OnceValues(func() (*ContainerInit, error) {
	logger = log15.New()
	logger.SetHandler(log15.DiscardHandler())
	c := newContainerInit(&Config{}, nil)
	return c, rpcplus.Register(c)
})

// followed serves the container over real RPC, and waits for what connected says.
func followed(t *testing.T) (c *ContainerInit, dial func() *Client, wait func(want bool)) {
	t.Helper()
	c, err := served()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "init") // a socket path has 108 characters at most
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "init.sock")
	go fdrpc.ListenAndServe(path)
	dial = func() *Client {
		t.Helper()
		for j := 0; ; j++ {
			client, err := NewClient(path)
			if err == nil {
				t.Cleanup(client.Close)
				return client
			}
			if j == 100 {
				t.Fatal(err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	wait = func(want bool) {
		t.Helper()
		for i := 0; i < 100; i++ {
			if c.connected() == want {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("connected is not %v after 5 s", want)
	}
	wait(false)
	return c, dial, wait
}

// signs sets how often flynn-host gives a sign of life, and how long it may give none.
func signs(t *testing.T, c *ContainerInit, every, limit time.Duration) {
	set := func(e, l time.Duration) (time.Duration, time.Duration) {
		c.streamsMtx.Lock()
		defer c.streamsMtx.Unlock()
		e, aliveEvery = aliveEvery, e
		l, c.hungAfter = c.hungAfter, l
		return e, l
	}
	e, l := set(every, limit)
	t.Cleanup(func() { set(e, l) })
}

// Real RPC: flynn-host counts as connected for as long as it follows the state.
func TestConnected(t *testing.T) {
	_, dial, wait := followed(t)
	for i := 0; i < 2; i++ {
		client := dial()
		client.StreamState()
		wait(true)
		client.Close()
		wait(false)
	}
}

// NEW-235: a flynn-host that hangs keeps its connection, and gives no sign of life. The
// job runs on after a while, and what was lost is told when flynn-host is back.
func TestAJobRunsOnWhenFlynnHostHangs(t *testing.T) {
	c, dial, wait := followed(t)
	signs(t, c, time.Hour, 2*time.Second)
	client := dial()
	client.StreamState()
	wait(true)
	job, reader := outputRigOf(t, c.connected)
	const lines = 5000
	begin := time.Now()
	within(t, writes(job, 1, lines), 20*time.Second, "a job with a flynn-host that hangs")
	if d := time.Since(begin); d < noHostWait {
		t.Errorf("output was dropped after %s", d)
	}

	// The same flynn-host goes on.
	if err := client.alive(); err != nil {
		t.Fatal(err)
	}
	if !c.connected() {
		t.Fatal("a flynn-host that gives a sign of life again is not connected")
	}
	got, lost, notes, last := 0, 0, 0, make(chan error, 1)
	go func() {
		for s := bufio.NewScanner(reader); s.Scan(); {
			if m := noteLine.FindStringSubmatch(s.Text()); m != nil {
				notes++
				fmt.Sscan(m[1], &lost)
				continue
			}
			got += len(s.Text()) + 1
			if strings.HasPrefix(s.Text(), "line 900000") {
				last <- nil
				return
			}
		}
	}()
	within(t, writes(job, 900000, 900000), time.Second, "one line")
	within(t, last, 5*time.Second, "the line after flynn-host reads again")
	if sum := got + lost - (lines+1)*99; notes != 1 || sum < 0 || sum > 1 {
		t.Errorf("%d notes, %d bytes came and %d are noted as dropped", notes, got, lost)
	}

	// Another one takes over: it counts from its first moment.
	wait(false)
	client.Close()
	signs(t, c, 100*time.Millisecond, 2*time.Second)
	dial().StreamState()
	wait(true)
	time.Sleep(3 * time.Second)
	if !c.connected() {
		t.Error("a flynn-host that gives signs of life is not connected")
	}
}

// NEW-235: flynn-host passes the output of `flynn run` and of a dump on to the client
// itself. A client that takes nothing for a long time (an import that is busy, a pager)
// is no flynn-host that hangs: the dump stays whole.
func TestAClientThatPausesLosesNothing(t *testing.T) {
	c, dial, wait := followed(t)
	signs(t, c, 100*time.Millisecond, time.Second)
	dial().StreamState()
	wait(true)
	job, reader := outputRigOf(t, c.connected)
	const lines = 10000
	done, read := writes(job, 1, lines), make(chan error, 1)
	go func() {
		in := bufio.NewReader(reader)
		for i := 1; i <= lines; i++ {
			if i == 1 || i == 3000 {
				time.Sleep(noHostWait + 3*time.Second)
			}
			l, err := in.ReadString('\n')
			if err != nil || !strings.HasPrefix(l, fmt.Sprintf("line %06d ", i)) || len(l) != 99 {
				read <- fmt.Errorf("line %d is %q (%v)", i, l, err)
				return
			}
		}
		read <- nil
	}()
	within(t, read, 30*time.Second, "the client")
	within(t, done, time.Second, "the job")
}

// A flynn-host from before NEW-235 (after a rollback) gives no signs of life. It counts
// as connected while it follows the state.
func TestAFlynnHostWithoutSignsOfLife(t *testing.T) {
	c, dial, wait := followed(t)
	signs(t, c, time.Hour, 500*time.Millisecond)
	client := dial()
	client.c.StreamGo("ContainerInit.StreamState", struct{}{}, make(chan *StateChange, 3))
	wait(true)
	time.Sleep(time.Second)
	if !c.connected() {
		t.Error("it does not count as connected")
	}

	// It takes over from one that gives signs, while that one still follows.
	newer := dial()
	newer.StreamState()
	time.Sleep(200 * time.Millisecond)
	newer.Close()
	time.Sleep(time.Second)
	if !c.connected() {
		t.Error("it does not count as connected after a newer one has gone")
	}
}

package pluginkit

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// serves makes l's primary one whose port takes connections while up says so.
func (l *loop) serves(s *Sightings, up func() bool) {
	s.Resolve = func(context.Context, string) ([]string, error) { return []string{"10.0.0.9"}, nil }
	s.Dial = func(_ context.Context, _, addr string) (net.Conn, error) {
		if !up() || addr != "10.0.0.9:1" {
			return nil, errors.New("refused")
		}
		c, _ := net.Pipe()
		return c, nil
	}
}

// Run a gives its position and ends at 60 s. Run b is up for four minutes and takes writes,
// but no read of the plugin gets an answer: the server is overloaded before it runs out of
// memory. The position of run a says nothing about it.
func TestALaterRunThatAnswersNoRead(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		listen bool
		want   string
	}{
		"a timeout":                              {fmt.Errorf("read: %w", os.ErrDeadlineExceeded), true, ErrNoSighting.Error()},
		"a driver that does not say why":         {driver.ErrBadConn, true, ErrNoSighting.Error()},
		"a timeout, and nothing listens":         {fmt.Errorf("dial: %w", os.ErrDeadlineExceeded), false, "100"},
		"it is refused: it did not start so far": {errors.New("connection refused"), false, "100"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLoop(t)
			l.serves(l.x, func() bool { return tc.listen })
			l.look(l.x, 58, "100", nil, upJob("a"))
			for at := 65; at < 300; at += 5 {
				l.look(l.x, at, "", tc.err, upJob("b"))
			}
			tc.listen = false
			jobs := []*ct.Job{endedJob("a", secs(60)), endedJob("b", secs(300)), endedJob("c", secs(310)), waits("d", 3)}
			l.look(l.x, 312, "", errors.New("refused"), jobs...)
			_ = l.ask(l.x, 315, jobs...)
			if got := l.ask(l.x, 330, jobs...); got != tc.want {
				t.Errorf("%q, want %q", got, tc.want)
			}
		})
	}
}

// The server of a short run can begin to listen right after a read of it was refused. That
// is no silent run: the next read tells.
func TestARunThatBeginsToListenDuringALook(t *testing.T) {
	starting := fmt.Errorf("%w: it recovers", ErrStarting)
	for name, tc := range map[string]struct {
		second error
		want   string
	}{"it starts": {starting, "100"}, "no answer": {driver.ErrBadConn, ErrNoSighting.Error()}} {
		l := newLoop(t)
		up := true
		l.serves(l.x, func() bool { return up })
		l.look(l.x, 58, "100", nil, upJob("a"))
		l.x.Look("db", "x:1", []*ct.Job{upJob("b")}, secs(65), func(addr string) (string, error) {
			if addr == "" {
				return "", errors.New("connection refused")
			}
			return "", tc.second
		})
		up = false
		l.look(l.x, 82, "", errors.New("refused"), ends()...)
		_ = l.ask(l.x, 210, ends()...)
		if got := l.ask(l.x, 220, ends()...); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// A primary that hangs from 5 s on can still take writes. When its host is lost later, its
// position is as old as it was read, not as the first read without an answer.
func TestTheHostOfAPrimaryThatHangsIsLost(t *testing.T) {
	for lost, want := range map[int]string{20: "100", 40: ErrNoSighting.Error()} {
		x, up, reads := &Sightings{}, true, 0
		(&loop{t: t}).serves(x, func() bool { return up })
		jobs := []*ct.Job{upJob("a")}
		x.Look("db", "x:1", jobs, secs(0), func(string) (string, error) { return "100", nil })
		hangs := func(string) (string, error) { reads++; return "", os.ErrDeadlineExceeded }
		for at := 5; at < lost; at += 5 {
			x.Look("db", "x:1", jobs, secs(at), hangs)
		}
		if seen, _ := x.Own("db"); seen.Position != "100" || !seen.At.Equal(secs(0)) || !seen.Answered.Equal(secs(lost-5)) || seen.Unsaid || reads != lost/5-1 {
			t.Errorf("%+v after %d reads", seen, reads)
		}
		up = false
		x.Look("db", "x:1", jobs, secs(lost), hangs)
		seen, err := x.Last("db", []*ct.Job{lostJob("a", secs(lost+10))}, secs(lost+10), secs(lost+60), 30*time.Second)
		got := seen.Position
		if err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("lost at %d s: %q, want %q", lost, got, want)
		}
	}
}

// The scheduler counts the restarts before the job that waits. The run that ended while the
// failover stopped the primary is one more, and all of them can have the position.
func TestTheOldestRunOfACrashLoopThatIsStopped(t *testing.T) {
	l := newLoop(t)
	l.look(l.x, 58, "100", nil, upJob("a"))
	l.look(l.x, 65, "", errors.New("refused"), upJob("b"))
	before := []*ct.Job{endedJob("a", secs(60)), endedJob("b", secs(70)), endedJob("c", secs(80)), waits("d", 3)}
	after := append(before[:3:3], endedJob("d", secs(211)))
	if seen, err := l.x.CrashStopped("db", before, after, secs(217), 30*time.Second); err != nil || seen.Position != "100" {
		t.Errorf("%+v %v", seen, err)
	}
}

// A job that never got a host did not run, whatever its time says.
func TestABlockedJobIsNoRunOfACrashLoop(t *testing.T) {
	l := newLoop(t)
	l.look(l.x, 58, "100", nil, upJob("a"))
	l.look(l.x, 65, "", errors.New("refused"), upJob("b"))
	blocked := endedJob("x", secs(90))
	blocked.State = ct.JobStateBlocked
	jobs := []*ct.Job{endedJob("a", secs(60)), endedJob("b", secs(70)), endedJob("c", secs(80)), blocked, waits("d", 3)}
	_ = l.ask(l.x, 200, jobs...)
	if got := l.ask(l.x, 210, jobs...); got != "100" {
		t.Errorf("%q", got)
	}
}

// The clock that wrote the mark can have been wrong by more than the pause itself.
func TestAMarkOfACrashFailoverInTheFuture(t *testing.T) {
	c := newCrashApps()
	for ahead, want := range map[time.Duration]bool{59 * time.Minute: false, time.Hour: true, 48 * time.Hour: true} {
		if err := MarkCrashFailover(c, "db", noon.Add(ahead)); err != nil {
			t.Fatal(err)
		}
		if got := crashFailoverUntil(c["db"], noon).IsZero(); got != want {
			t.Errorf("%v ahead: a failover is allowed: %v", ahead, got)
		}
	}
}

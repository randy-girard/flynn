// Package pluginhttptest checks that the program of a plugin serves with pluginhttp.Run.
package pluginhttptest

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// MainRefuses runs main in a process of its own with env (KEY=value) set. It must end with an
// error that says want, without serving. The test that calls MainRefuses does nothing else.
func MainRefuses(t *testing.T, main func(), want string, env ...string) {
	t.Helper()
	if os.Getenv(inChild) != "" {
		main()
		return
	}
	cmd, out := child(t, append(env, "PORT=0"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	late := time.AfterFunc(time.Minute, func() { cmd.Process.Kill() })
	defer late.Stop()
	if err := cmd.Wait(); err == nil || !strings.Contains(out.String(), want) {
		t.Fatalf("%v, want an error with %q\n%s", err, want, out.String())
	}
}

func child(t *testing.T, env []string) (*exec.Cmd, *bytes.Buffer) {
	out := new(bytes.Buffer)
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(append(os.Environ(), inChild+"=1"), env...)
	cmd.Stdout, cmd.Stderr = out, out
	return cmd, out
}

// BodyIsLimited sends r to h with a body of 8 MiB. h must read some of it, and must stop early
// (pluginhttp.LimitBody).
func BodyIsLimited(t *testing.T, h http.Handler, r *http.Request) {
	t.Helper()
	body := &counter{Reader: io.LimitReader(io.MultiReader(strings.NewReader(`{"pad":"`), endless{}), 8<<20)}
	r.Body, r.ContentLength = io.NopCloser(body), -1
	h.ServeHTTP(httptest.NewRecorder(), r)
	if body.n == 0 || body.n > 2<<20 {
		t.Errorf("%s %s has read %d bytes of the body", r.Method, r.URL.Path, body.n)
	}
}

type endless struct{}

func (endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

type counter struct {
	io.Reader
	n int
}

func (c *counter) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.n += n
	return n, err
}

// UsesRun fails when the package under test serves without pluginhttp.Run. It is for a main
// that MainEnds cannot start, or not in the way that production does: one that needs a database.
func UsesRun(t *testing.T) {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		found = found || bytes.Contains(src, []byte("pluginhttp.Run("))
		if bytes.Contains(src, []byte("http.ListenAndServe")) {
			t.Errorf("%s has a bare http.ListenAndServe", file)
		}
	}
	if !found {
		t.Error("no pluginhttp.Run")
	}
}

const inChild = "PLUGINHTTPTEST_MAIN"

// MainEnds runs main in a process of its own, with PORT and env (KEY=value) set, and stops it
// as flynn-host does. A main with a bare http.ListenAndServe dies of the signal, with the
// requests that it runs. The test that calls MainEnds does nothing else.
func MainEnds(t *testing.T, main func(), env ...string) {
	t.Helper()
	if os.Getenv(inChild) != "" {
		main()
		return
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	port := addr[strings.LastIndex(addr, ":")+1:]

	cmd, out := child(t, append(env, "PORT="+port))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	defer cmd.Process.Kill()

	limit := time.Now().Add(time.Minute)
	for {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			conn.Close()
			break
		}
		select {
		case err := <-ended:
			t.Fatalf("main ended before it served: %v\n%s", err, out.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(limit) {
			t.Fatalf("nothing serves on %s", addr)
		}
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("SIGTERM: %v, want a clean end\n%s", err, out.String())
		}
	case <-time.After(time.Minute):
		t.Fatal("main still runs after SIGTERM")
	}
}

package proxy

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// earlyBackend answers each request with answer after it read 16 KiB of the body, and then
// reads no more. It keeps the connection until the router closes it.
func earlyBackend(t *testing.T, answer func(w io.Writer)) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				req, err := http.ReadRequest(bufio.NewReader(conn))
				if err != nil {
					return
				}
				io.CopyN(io.Discard, req.Body, 16<<10)
				answer(conn)
				time.Sleep(3 * time.Second)
			}()
		}
	}()
	return l.Addr().String()
}

// stalledUpload sends a chunk of a body that goes on, and then nothing.
func stalledUpload(t *testing.T, srv *httptest.Server, chunk int) net.Conn {
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", chunk, strings.Repeat("a", chunk))
	return conn
}

func shortEarlyWait(t *testing.T) {
	old := earlyAnswerWait
	earlyAnswerWait = 500 * time.Millisecond
	t.Cleanup(func() { earlyAnswerWait = old })
}

// EDGE-105: the client got the answer late or never, and its connection stayed open.
func TestEarlyAnswerClosesStalledClientConnection(t *testing.T) {
	shortEarlyWait(t)
	for name, body := range map[string]string{"short": "refused", "long": strings.Repeat("refused ", 200000)} {
		t.Run(name, func(t *testing.T) {
			addr := earlyBackend(t, func(w io.Writer) {
				fmt.Fprintf(w, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
			})
			srv := httptest.NewServer(newTestProxy(addr))
			defer srv.Close()
			conn := stalledUpload(t, srv, 64<<10)
			start := time.Now()
			r := bufio.NewReader(conn)
			res, err := http.ReadResponse(r, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(res.Body)
			if err != nil || string(got) != body {
				t.Fatalf("%d of %d bytes of the answer: %v", len(got), len(body), err)
			}
			if _, err := r.ReadByte(); err != io.EOF {
				t.Errorf("the connection stays open: %v", err)
			}
			if d := time.Since(start); d > 2500*time.Millisecond {
				t.Errorf("after %s", d)
			}
		})
	}
}

// endless is a body that a client sends for as long as somebody takes it.
type endless struct{ n int }

func (e *endless) Read(p []byte) (int, error) {
	e.n += len(p)
	return copy(p, bytes.Repeat([]byte("a"), len(p))), nil
}

func TestEarlyAnswerReachesSendingChunkedClient(t *testing.T) {
	shortEarlyWait(t)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		io.CopyN(io.Discard, req.Body, 256<<10)
		http.Error(w, "too large", http.StatusRequestEntityTooLarge)
	}))
	defer backend.Close()
	srv := httptest.NewServer(newTestProxy(backend.Listener.Addr().String()))
	defer srv.Close()
	for i := 0; i < 10; i++ {
		res, err := http.Post(srv.URL, "application/octet-stream", &endless{})
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 413 || string(body) != "too large\n" {
			t.Fatalf("try %d: status %d, %q", i, res.StatusCode, body)
		}
	}
}

// The limit is for a client that is silent, and only until the answer. An answer that takes
// longer is not cut, and the connection can be used again when the body did end.
func TestEarlyAnswerThatTakesLongIsWhole(t *testing.T) {
	shortEarlyWait(t)
	const parts = 10
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.NewResponseController(w).EnableFullDuplex()
		for i := 0; i < parts; i++ {
			fmt.Fprintf(w, "part %d\n", i)
			w.(http.Flusher).Flush()
			time.Sleep(150 * time.Millisecond)
		}
	}))
	defer backend.Close()
	srv := httptest.NewServer(newTestProxy(backend.Listener.Addr().String()))
	defer srv.Close()
	for _, ends := range []bool{true, false} {
		conn := stalledUpload(t, srv, 10)
		if ends {
			time.Sleep(100 * time.Millisecond)
			io.WriteString(conn, "0\r\n\r\n")
		}
		r := bufio.NewReader(conn)
		res, err := http.ReadResponse(r, nil)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		if n := strings.Count(string(body), "part"); err != nil || n != parts {
			t.Errorf("the body ends %t: %d parts, %v", ends, n, err)
		}
		if res.Close == ends {
			t.Errorf("the body ends %t: Connection: close is %t", ends, res.Close)
		}
	}
}

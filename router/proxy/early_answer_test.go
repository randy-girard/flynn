package proxy

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	router "github.com/randy-girard/flynn/router/types"
	"golang.org/x/net/http2"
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

func dial(t *testing.T, srv *httptest.Server) net.Conn {
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	return conn
}

// stalledUpload sends a chunk of a body that goes on, and then nothing.
func stalledUpload(t *testing.T, srv *httptest.Server, chunk int) net.Conn {
	conn := dial(t, srv)
	fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", chunk, strings.Repeat("a", chunk))
	return conn
}

// slowUpload goes on with its body, a byte at a time.
func slowUpload(t *testing.T, srv *httptest.Server) net.Conn {
	conn := stalledUpload(t, srv, 16<<10)
	go func() {
		for err := error(nil); err == nil; _, err = io.WriteString(conn, "1\r\na\r\n") {
			time.Sleep(50 * time.Millisecond)
		}
	}()
	return conn
}

// requestBodies returns the goroutines that are in a requestBody.
func requestBodies() (all string) {
	stacks := make([]byte, 1<<20)
	for _, g := range strings.Split(string(stacks[:runtime.Stack(stacks, true)]), "\n\n") {
		if strings.Contains(g, "(*requestBody)") {
			all += g + "\n\n"
		}
	}
	return all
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
			proxy := newTestProxy(addr)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				proxy.ServeHTTP(w, req)
				if all := requestBodies(); all != "" {
					t.Errorf("the client is still read after the answer: %s", all)
				}
			}))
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
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		io.CopyN(io.Discard, req.Body, 256<<10)
		http.Error(w, "too large", http.StatusRequestEntityTooLarge)
	}))
	defer backend.Close()
	srv := httptest.NewServer(newTestProxy(backend.Listener.Addr().String()))
	defer srv.Close()
	for i, start := 0, time.Now(); i < 10; i++ {
		res, err := http.Post(srv.URL, "application/octet-stream", &endless{})
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 413 || string(body) != "too large\n" {
			t.Fatalf("try %d: status %d, %q", i, res.StatusCode, body)
		}
		if d := time.Since(start); d > earlyAnswerWait {
			t.Fatalf("try %d: after %s, the rest is large and nobody waits for it", i, d)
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
	for i := 0; i < 4; i++ {
		ends, expects := i%2 == 0, i >= 2
		conn := dial(t, srv)
		r := bufio.NewReader(conn)
		io.WriteString(conn, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n")
		if expects {
			io.WriteString(conn, "Expect: 100-continue\r\n\r\n")
			if res, err := http.ReadResponse(r, nil); err != nil || res.StatusCode != 100 {
				t.Fatalf("no 100 Continue: %v, %v", res, err)
			}
		} else {
			io.WriteString(conn, "\r\n")
		}
		io.WriteString(conn, "1\r\na\r\n")
		if ends {
			time.Sleep(100 * time.Millisecond)
			io.WriteString(conn, "0\r\n\r\n")
		}
		res, err := http.ReadResponse(r, nil)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		if n := strings.Count(string(body), "part"); err != nil || n != parts {
			t.Errorf("100-continue %t, the body ends %t: %d parts, %v", expects, ends, n, err)
		}
		if res.Close == ends {
			t.Errorf("100-continue %t, the body ends %t: Connection: close is %t", expects, ends, res.Close)
		}
		if ends {
			io.WriteString(conn, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 1\r\n\r\na")
			res, err := http.ReadResponse(r, nil)
			if err != nil {
				t.Fatalf("the next request on the connection: %v", err)
			}
			if body, err := io.ReadAll(res.Body); err != nil || strings.Count(string(body), "part") != parts {
				t.Errorf("the next request on the connection: %q, %v", body, err)
			}
		}
	}
}

// quietStream answers a POST with one event and says nothing more. gone gets a value when
// its request ends.
func quietStream(t *testing.T) (addr string, gone chan struct{}) {
	gone = make(chan struct{}, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.NewResponseController(w).EnableFullDuplex()
		go io.Copy(io.Discard, req.Body) // net/http tells of the end of a client that it reads
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: 1\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-req.Context().Done():
			gone <- struct{}{}
		case <-time.After(5 * time.Second):
		}
	}))
	t.Cleanup(backend.Close)
	return backend.Listener.Addr().String(), gone
}

// A client can go away while the backend is silent. The request ended only with the next
// byte of the answer, and until then it held a place in the app's concurrency limit.
func TestClientThatLeavesAfterAnEarlyAnswer(t *testing.T) {
	for _, proto := range []string{"HTTP/1.1", "HTTP/2"} {
		for _, rest := range []string{"none", "the end", "large"} {
			t.Run(proto+", rest of the body: "+rest, func(t *testing.T) {
				if proto == "HTTP/1.1" {
					shortEarlyWait(t)
				}
				addr, gone := quietStream(t)
				proxy := newTestProxy(addr)
				left := make(chan struct{}, 1)
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					defer func() { left <- struct{}{} }()
					proxy.ServeHTTP(w, req)
				}))
				body, send := io.Pipe()
				var conn net.Conn
				client := &http.Client{}
				if proto == "HTTP/2" {
					http2.ConfigureServer(srv.Config, nil)
					srv.TLS = srv.Config.TLSConfig
					srv.StartTLS()
					client.Transport = &http2.Transport{DialTLS: func(network, addr string, cfg *tls.Config) (c net.Conn, err error) {
						conn, err = tls.Dial(network, addr, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}})
						return conn, err
					}}
				} else {
					srv.Start()
					client.Transport = &http.Transport{Dial: func(network, addr string) (c net.Conn, err error) {
						conn, err = net.Dial(network, addr)
						return conn, err
					}}
				}
				defer srv.Close()
				defer send.Close()
				req, err := http.NewRequest("POST", srv.URL, body)
				if err != nil {
					t.Fatal(err)
				}
				go func() {
					io.WriteString(send, "half")
					time.Sleep(200 * time.Millisecond) // The backend has answered.
					switch rest {
					case "the end":
						send.Close()
					case "large":
						io.WriteString(send, strings.Repeat("a", 1<<20))
					}
				}()
				start := time.Now()
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				if d := time.Since(start); d > 2*time.Second {
					t.Errorf("the answer came after %s", d)
				}
				event := make([]byte, 9)
				if _, err := io.ReadFull(res.Body, event); err != nil || string(event) != "data: 1\n\n" {
					t.Fatalf("%q, %v", event, err)
				}
				time.Sleep(300 * time.Millisecond)
				select {
				case <-left:
					t.Fatal("the answer ended with the client still there")
				default:
				}
				conn.Close()
				for name, c := range map[string]chan struct{}{"the backend still has the request": gone, "the request still has its place": left} {
					select {
					case <-c:
					case <-time.After(2 * time.Second):
						t.Error(name)
					}
				}
			})
		}
	}
}

// earlyAnswerWait is a limit for all of the rest: a client that goes on slowly gets the
// answer then too, and all of it.
func TestEarlyAnswerReachesSlowClient(t *testing.T) {
	shortEarlyWait(t)
	answer := strings.Repeat("refused ", 200000)
	addr := earlyBackend(t, func(w io.Writer) {
		fmt.Fprintf(w, "HTTP/1.1 403 Forbidden\r\nContent-Length: %d\r\n\r\n%s", len(answer), answer)
	})
	srv := httptest.NewServer(newTestProxy(addr))
	defer srv.Close()
	conn := slowUpload(t, srv)
	start := time.Now()
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Errorf("the answer came after %s", d)
	}
	if got, err := io.ReadAll(res.Body); err != nil || string(got) != answer || !res.Close {
		t.Errorf("%d of %d bytes, Connection: close is %t: %v", len(got), len(answer), res.Close, err)
	}
}

// Nobody has asked this client for its body, and a refusal is no reason to.
func TestRefusalAsksForNoBody(t *testing.T) {
	shortEarlyWait(t)
	proxy := NewReverseProxy(ReverseProxyConfig{
		BackendListFunc: func() []*router.Backend { return nil },
		RequestTracker:  nopTracker{}, Logger: log15.New(), Service: "test",
	})
	srv := httptest.NewServer(proxy)
	defer srv.Close()
	conn := dial(t, srv)
	io.WriteString(conn, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\nExpect: 100-continue\r\n\r\n")
	r := bufio.NewReader(conn)
	res, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 503 || !res.Close {
		t.Errorf("status %d, Connection: close is %t", res.StatusCode, res.Close)
	}
	io.Copy(io.Discard, res.Body)
	if _, err := r.ReadByte(); err != io.EOF {
		t.Errorf("the connection stays open: %v", err)
	}
}

// The request ends also when there is no answer: nothing of it stays.
func TestNothingStaysOfAnUploadWithoutAnAnswer(t *testing.T) {
	shortEarlyWait(t)
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	go func() {
		for {
			conn, err := backend.Accept()
			if err != nil {
				return
			}
			io.CopyN(io.Discard, conn, 1<<10)
			conn.Close()
		}
	}()
	srv := httptest.NewServer(newTestProxy(backend.Addr().String()))
	defer srv.Close()
	r := bufio.NewReader(slowUpload(t, srv))
	res, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 503 {
		t.Errorf("status %d", res.StatusCode)
	}
	io.Copy(io.Discard, res.Body)
	if _, err := r.ReadByte(); err != io.EOF {
		t.Errorf("the connection stays open: %v", err)
	}
	for i := 0; ; i++ {
		all := requestBodies()
		if all == "" {
			return
		}
		if i == 20 {
			t.Fatalf("still there: %s", all)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

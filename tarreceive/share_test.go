package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/randy-girard/flynn/controller/authz"
)

// CORE-90: no user keeps the others from pushing.

func within(t *testing.T, what string, c <-chan string) string {
	t.Helper()
	select {
	case s := <-c:
		return s
	case <-time.After(5 * time.Second):
		t.Fatalf("no %s", what)
		return ""
	}
}

func TestTheLayerOfAUserDoesNotWaitForTheOneOfAnother(t *testing.T) {
	for slots, name := range map[int64]string{defaultLayerConcurrency: "default", 8: "many", 0: "no limit"} {
		t.Run(name, func(t *testing.T) { testLayersOfUsersAtOnce(t, slots) })
	}
}

func testLayersOfUsersAtOnce(t *testing.T, slots int64) {
	u := newUsersServer(t)
	u.setConcurrency(slots)
	a := u.grants(u.login("a"), "a", on("app-1", authz.PermAppDeploy))
	b := u.grants(u.login("b"), "b", on("app-2", authz.PermAppDeploy))
	started, stop := make(chan string, 9), make(chan struct{})
	u.squash = func(src, dst string) error {
		files, _ := os.ReadDir(src)
		started <- files[0].Name()
		<-stop
		return fakeSquash(src, dst)
	}
	codes := make(chan int, 9)
	push := func(token, app, name string) {
		body, id := filesTar(t, 1, 1, "-"+name)
		go func() { codes <- postLayer(u.server, "/layer/"+id+"?app="+app, body, bearer(token)).Code }()
	}
	push(a, "app-1", "a")
	within(t, "layer of a", started)
	push(a, "app-1", "a2") // waits for the first one of the same user
	waitFor(t, "layer that waits", func() bool { return u.unpackTurns.waiting() == 1 })
	push(b, "app-2", "b")
	if name := within(t, "layer of b", started); name != "0-b" {
		t.Errorf("the second one is %s", name)
	}
	push(u.build("app-3"), "app-3", "build")
	if name := within(t, "layer of the build", started); name != "0-build" {
		t.Errorf("the third one is %s", name)
	}
	close(stop)
	for range 4 {
		if code := <-codes; code != 200 {
			t.Errorf("a layer = %d", code)
		}
	}
}

func TestTheSlotsForUnpacking(t *testing.T) {
	for slots, want := range map[int64]int{0: 0, 1: 1, 2: 1, 3: 2, 4: 2, 5: 3} {
		s := &server{}
		s.setConcurrency(slots)
		if got := s.userUnpacks(); got != want || int64(cap(s.sem)) != slots {
			t.Errorf("of %d the users have %d, want %d", slots, got, want)
		}
	}
}

// mksquashfsThat puts a mksquashfs into the PATH that does what the script says.
func (u *usersServer) mksquashfsThat(script string) {
	u.t.Helper()
	dir := u.t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "mksquashfs"), []byte("#!/bin/sh\n"+script+"\n"), 0755); err != nil {
		u.t.Fatal(err)
	}
	u.t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	u.squash = nil
}

func TestMksquashfsHasALimitOfMemory(t *testing.T) {
	u := newUsersServer(t)
	args := filepath.Join(t.TempDir(), "args")
	u.mksquashfsThat(`echo "$@" > ` + args + `; echo x > "$2"`)
	body, id := layerTar(t, "x")
	if rec := postLayer(u.server, "/layer/"+id+"?app=app-1", body, clusterKey); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	got, err := os.ReadFile(args)
	if err != nil || !strings.Contains(string(got), " -mem 512M") || !strings.Contains(string(got), " -processors ") {
		t.Errorf("mksquashfs %s, %v", got, err)
	}
}

func TestTheLayerOfAUserHasATime(t *testing.T) {
	u := newUsersServer(t)
	u.tempDir = t.TempDir()
	user := u.grants(u.login("a"), "a", on("app-1", authz.PermAppDeploy))
	u.unpackTime = 200 * time.Millisecond
	body, id := layerTar(t, "x")

	u.mksquashfsThat(`exec sleep 20`)
	start := time.Now()
	rec := postLayer(u.server, "/layer/"+id+"?app=app-1", body, bearer(user))
	if rec.Code != http.StatusRequestTimeout || strings.Contains(rec.Body.String(), `"retry":true`) || time.Since(start) > 5*time.Second {
		t.Errorf("after %s %d %s", time.Since(start), rec.Code, rec.Body.String())
	}
	if left, _ := os.ReadDir(u.tempDir); len(left) != 0 || testHeld(u.disk) != 0 || u.unpackTurns.all != 0 || len(u.sem) != 0 {
		t.Errorf("left: %v, %d bytes, %d turns, %d slots", left, testHeld(u.disk), u.unpackTurns.all, len(u.sem))
	}

	u.mksquashfsThat(`sleep 0.5; echo x > "$2"`)
	for name, auth := range map[string]func(*http.Request){"a build": bearer(u.build("app-1")), "an admin": clusterKey} {
		if rec := postLayer(u.server, "/layer/"+id+"?app=app-1", body, auth); rec.Code != 200 {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body.String())
		}
	}

	// Unpacking stops too. The time is longer for a larger layer.
	u.unpackTime = -time.Hour
	u.squash = fakeSquash
	if rec := postLayer(u.server, "/layer/"+id+"?app=app-1", body, bearer(user)); rec.Code != http.StatusRequestTimeout {
		t.Errorf("unpacking = %d %s", rec.Code, rec.Body.String())
	}
	u.unpackTime = 5 * time.Minute
	if got := u.timeToUnpack(3 << 29); got != 8*time.Minute {
		t.Errorf("1.5 GiB have %s", got)
	}
}

func TestTheLayerOfAUserEndsWithItsRequest(t *testing.T) {
	u := newUsersServer(t)
	u.tempDir = t.TempDir()
	user := u.grants(u.login("a"), "a", on("app-1", authz.PermAppDeploy))
	u.mksquashfsThat(`exec sleep 20`)
	body, id := layerTar(t, "x")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan string, 1)
	go func() {
		postLayer(u.server, "/layer/"+id+"?app=app-1", body, func(r *http.Request) {
			bearer(user)(r)
			*r = *r.WithContext(ctx)
		})
		done <- ""
	}()
	waitFor(t, "a layer that is made", func() bool { return len(u.sem) == 1 })
	cancel()
	within(t, "end", done)
	if left, _ := os.ReadDir(u.tempDir); len(left) != 0 || len(u.up.list()) != 0 {
		t.Errorf("left %v, stored %v", left, u.up.list())
	}
}

// A client that sends a byte now and then is never idle.
func TestTheLayerOfAUserHasAMinimumRate(t *testing.T) {
	u := newUsersServer(t)
	user := u.grants(u.login("a"), "a", on("app-1", authz.PermAppDeploy))
	u.minRate, u.rateWindow = 1<<20, 300*time.Millisecond
	srv := stallServer(t, u.server)
	_, stored := layerTar(t, "stored")
	trickle := func(token, path string) (int, string) {
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "POST %s?app=app-1 HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: 100000\r\n\r\n", path, token)
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(20 * time.Millisecond):
					conn.Write([]byte(" "))
				}
			}
		}()
		conn.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		msg := make([]byte, 1000)
		n, _ := res.Body.Read(msg)
		return res.StatusCode, string(msg[:n])
	}
	u.layers["app-1/"+stored] = image(stored).Rootfs[0].Layers[0]
	for name, path := range map[string]string{"a layer": "/layer/" + strings.Repeat("c", 64), "a stored layer": "/layer/" + stored, "a manifest": "/artifact"} {
		if code, msg := trickle(user, path); code != http.StatusRequestTimeout || !strings.Contains(msg, "MIN_UPLOAD_RATE") {
			t.Errorf("%s = %d %s", name, code, msg)
		}
	}
	if code, msg := trickle(u.build("app-1"), "/layer/"+strings.Repeat("d", 64)); code != 0 {
		t.Errorf("a build = %d %s", code, msg)
	}
	u.minRate = 0
	if code, msg := trickle(user, "/layer/"+strings.Repeat("e", 64)); code != 0 {
		t.Errorf("without a rate = %d %s", code, msg)
	}
}

// An upload holds a slot and its part of the disk while it runs. One that is only just fast enough
// could do that for days with a large layer, so a large one has to arrive faster.
func TestALargeLayerHasToArriveFaster(t *testing.T) {
	u := newUsersServer(t)
	user := u.grants(u.login("a"), "a", on("app-1", authz.PermAppDeploy))
	u.minRate, u.rateWindow, u.longestUpload = 1000, 300*time.Millisecond, time.Second
	srv := stallServer(t, u.server)
	send := func(length int) (int, string) { // 5,000 bytes a second
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "POST /layer/%s?app=app-1 HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n", strings.Repeat("c", 64), user, length)
		go func() {
			for sent := 0; sent < length; sent += 100 {
				if _, err := conn.Write(make([]byte, 100)); err != nil {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		msg, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(msg)
	}
	if code, msg := send(1 << 20); code != http.StatusRequestTimeout || !strings.Contains(msg, "(1048576 bytes) a second") {
		t.Errorf("a large layer = %d %s", code, msg)
	}
	if code, msg := send(3000); code != http.StatusInternalServerError { // it arrived: only its name is wrong
		t.Errorf("a small layer at the same speed = %d %s", code, msg)
	}
	u.minRate = 0
	if code, _ := send(1 << 20); code != 0 {
		t.Errorf("without a rate = %d", code)
	}
}

// Somebody who has no upload in progress finds a slot, and who waits for one gets it.
func TestAnUploadOfAUserWaitsForASlot(t *testing.T) {
	u := newUsersServer(t)
	a := u.grants(u.login("a"), "a", on("app-1", authz.PermAppDeploy))
	b := u.grants(u.login("b"), "b", on("app-2", authz.PermAppDeploy))
	u.uploads = make(chan struct{}, 4)
	u.slotWait = 50 * time.Millisecond
	first := u.declares(a, "app-1", 100)
	body, id := layerTar(t, "x")
	send := func(token, app string) *httptest.ResponseRecorder {
		return postLayer(u.server, "/layer/"+id+"?app="+app, body, bearer(token))
	}
	if rec := send(a, "app-1"); rec.Code != 503 || !strings.Contains(rec.Body.String(), "half of MAX_CONCURRENT_UPLOADS=4") {
		t.Errorf("the last slot = %d %s", rec.Code, rec.Body.String())
	}
	if rec := send(b, "app-2"); rec.Code != 200 {
		t.Errorf("another user = %d %s", rec.Code, rec.Body.String())
	}
	u.slotWait = time.Minute
	go func() {
		waitFor(t, "waiting upload", func() bool { return u.uploadTurns.waiting() == 1 })
		first()
	}()
	if rec := send(a, "app-1"); rec.Code != 200 {
		t.Errorf("after the wait = %d %s", rec.Code, rec.Body.String())
	}
}

package server_test

import (
	"bytes"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/discoverd/server"
	hh "github.com/randy-girard/flynn/pkg/httphelper"
)

// A leader that loses its followers in the middle of a write cannot tell
// whether the write is in. It said "Something went wrong", and a scale of Kafka
// ended half way because of it (NEW-216).
func TestStore_LostLeadershipIsRetryable(t *testing.T) {
	a := MustOpenStore()
	defer a.Close()
	b := NewStore()
	b.EnableSingleNode = false
	if err := b.Open(); err != nil {
		t.Fatal(err)
	}
	if err := a.AddPeer(b.Advertise.String()); err != nil {
		b.Close()
		t.Fatal(err)
	}
	if err := a.AddService("service0", nil); err != nil {
		b.Close()
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	err := a.AddService("service1", nil)
	if !hh.IsRetryableError(err) {
		t.Errorf("a write without a quorum: %v, want a retryable error", err)
	}
	if err == nil || strings.Contains(err.Error(), "Something went wrong") {
		t.Errorf("the error does not say what happened: %v", err)
	}
}

func TestStore_SetServiceMeta_SameWriteTwice(t *testing.T) {
	s := MustOpenStore()
	defer s.Close()
	if err := s.AddService("service0", nil); err != nil {
		t.Fatal(err)
	}
	set := func(id, data string, index uint64) (uint64, error) {
		m := &discoverd.ServiceMeta{Data: []byte(data), Index: index, WriteID: id}
		err := s.SetServiceMeta("service0", m)
		return m.Index, err
	}
	first, err := set("w1", `"foo"`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := set("w1", `"foo"`, 0); err != nil || again != first {
		t.Errorf("the same write again: index %d %v, want %d", again, err, first)
	}
	if got := s.ServiceMeta("service0"); got.Index != first || got.WriteID != "" {
		t.Errorf("stored %+v, want index %d and no write id", got, first)
	}
	// Another writer with the same data lost.
	if _, err := set("w2", `"foo"`, 0); !hh.IsObjectExistsError(err) {
		t.Errorf("another write with the same data: %v, want a conflict", err)
	}
	second, err := set("w3", `"bar"`, first)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := set("w3", `"bar"`, first); err != nil || again != second {
		t.Errorf("the same update again: index %d %v, want %d", again, err, second)
	}
	// Somebody has changed it since: the first writer must look again.
	if _, err := set("w1", `"foo"`, 0); !hh.IsObjectExistsError(err) {
		t.Errorf("an old write again: %v, want a conflict", err)
	}
	// Also when that was a client which sends no ID.
	third, err := set("", `"foo"`, second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := set("w3", `"bar"`, first); !hh.IsPreconditionFailedError(err) {
		t.Errorf("an old write after one without an ID: %v, want a conflict", err)
	}
	if second, err = set("w3", `"bar"`, third); err != nil {
		t.Fatal(err)
	}
	// A service with the same name later is another one.
	if err := s.RemoveService("service0"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddService("service0", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := set("w3", `"bar"`, second); !hh.IsPreconditionFailedError(err) {
		t.Errorf("a write for the removed service: %v, want a conflict", err)
	}
}

// NEW-234: these writes carry no ID, because sent twice they give the same state and
// the same answer. Only AddService says that the service exists, and every caller takes
// that as done.
func TestStore_WritesWithoutAnIDTwice(t *testing.T) {
	s := MustOpenStore()
	defer s.Close()
	if err := s.AddService("service0", &discoverd.ServiceConfig{LeaderType: discoverd.LeaderTypeManual}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddService("service0", nil); !server.IsServiceExists(err) {
		t.Errorf("the service again: %v", err)
	}
	if got := s.Config("service0"); got.LeaderType != discoverd.LeaderTypeManual {
		t.Errorf("the second write changed the service: %+v", got)
	}
	for _, id := range []string{"inst0", "inst1"} {
		if err := s.AddInstance("service0", &discoverd.Instance{ID: id, Addr: id + ":1", Proto: "tcp"}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := s.SetServiceLeader("service0", "inst1"); err != nil {
			t.Errorf("leader, write %d: %v", i, err)
		}
		if l, err := s.ServiceLeader("service0"); err != nil || l == nil || l.ID != "inst1" {
			t.Errorf("leader after write %d: %v %v", i, l, err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := s.RemoveInstance("service0", "inst0"); err != nil {
			t.Errorf("remove, write %d: %v", i, err)
		}
	}
	// Also when it was the last one.
	for i := 0; i < 2; i++ {
		if err := s.RemoveInstance("service0", "inst1"); err != nil {
			t.Errorf("remove of the last one, write %d: %v", i, err)
		}
	}
}

type snapshotSink struct {
	bytes.Buffer
}

func (*snapshotSink) ID() string    { return "test" }
func (*snapshotSink) Cancel() error { return nil }
func (*snapshotSink) Close() error  { return nil }

func TestStore_WriteIDsInSnapshots(t *testing.T) {
	s := MustOpenStore()
	defer s.Close()
	// The snapshot of a version that did not know write ids.
	old := `{"services":{"service0":{}},"metas":{"service0":{"data":"foo","index":7}},"leaders":{},"instances":{"service0":{}}}`
	if err := s.Restore(io.NopCloser(strings.NewReader(old))); err != nil {
		t.Fatal(err)
	}
	m := &discoverd.ServiceMeta{Data: []byte(`"bar"`), Index: 7, WriteID: "w1"}
	if err := s.SetServiceMeta("service0", m); err != nil {
		t.Fatal(err)
	}

	snap, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	sink := &snapshotSink{}
	if err := snap.Persist(sink); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(io.NopCloser(&sink.Buffer)); err != nil {
		t.Fatal(err)
	}
	again := &discoverd.ServiceMeta{Data: []byte(`"bar"`), Index: 7, WriteID: "w1"}
	if err := s.SetServiceMeta("service0", again); err != nil || again.Index != m.Index {
		t.Errorf("the same write after a restore: index %d %v, want %d", again.Index, err, m.Index)
	}
}

// The client sends the write again, and the server knows it.
func TestClient_SetMetaAcrossALeaderChange(t *testing.T) {
	h := NewHandler()
	var ids []string
	h.Store.SetServiceMetaFn = func(_ string, m *discoverd.ServiceMeta) error {
		ids = append(ids, m.WriteID)
		if len(ids) == 1 {
			return server.ErrUnsettled // the write is in, and the leader is gone
		}
		m.Index = 9
		return nil
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	svc := discoverd.NewClientWithURL(srv.URL).Service("service0")

	m := &discoverd.ServiceMeta{Data: []byte(`"foo"`), Index: 4}
	if err := svc.SetMeta(m); err != nil {
		t.Fatal(err)
	}
	if m.Index != 9 || m.WriteID != "" || string(m.Data) != `"foo"` {
		t.Errorf("meta after the write: %+v", m)
	}
	if len(ids) != 2 || ids[0] == "" || ids[0] != ids[1] {
		t.Errorf("write ids %q, want one that is sent twice", ids)
	}
	if err := svc.SetMeta(m); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 3 || ids[2] == ids[0] {
		t.Errorf("write ids %q, want another one for another write", ids)
	}
}

// A client from before the write ids would take its own write for somebody
// else's when it sends it again.
func TestHandler_UnsettledMetaOfAnOldClient(t *testing.T) {
	h := NewHandler()
	h.Store.SetServiceMetaFn = func(string, *discoverd.ServiceMeta) error { return server.ErrUnsettled }
	w := httptest.NewRecorder()
	h.ServeHTTP(w, MustNewHTTPRequest("PUT", "/services/abc/meta", strings.NewReader(`{"data":"foo","index":1}`)))
	if w.Code != 503 || !strings.Contains(w.Body.String(), `"retry":false`) || strings.Contains(w.Body.String(), "Something went wrong") {
		t.Errorf("%d %s", w.Code, w.Body.String())
	}
}

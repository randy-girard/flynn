package tenantbackup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// streamDB is a DumpClient over a map: database to content.
type streamDB struct {
	data    map[string][]byte
	dumpErr error
	calls   []string
}

func (d *streamDB) ListDatabases(_ context.Context, url string) ([]string, error) {
	var names []string
	for name := range d.data {
		names = append(names, name)
	}
	return names, nil
}

func (d *streamDB) DumpDatabase(_ context.Context, url, db string, w io.Writer) error {
	d.calls = append(d.calls, url+" dump "+db)
	_, err := w.Write(d.data[db])
	return errors.Join(err, d.dumpErr)
}

func (d *streamDB) RestoreDatabase(_ context.Context, url, db string, r io.Reader) error {
	d.calls = append(d.calls, url+" restore "+db)
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	d.data[db] = b
	return nil
}

// stream is a Stream whose main database is main.
func (d *streamDB) stream(main string) Stream {
	return Stream{
		Dump: d, ConnURL: "url", Main: main,
		Policy: IdentPolicy{Reserved: []string{"system"}},
		Ready:  func(context.Context) error { d.calls = append(d.calls, "ready"); return nil },
		Empty: func(_ context.Context, db string) error {
			d.calls = append(d.calls, "empty "+db)
			if len(d.data[db]) > 0 {
				return errors.New("it has tables")
			}
			return nil
		},
	}
}

func exported(t *testing.T, d *streamDB, main string) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := d.stream(main).Export(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestStreamCarriesEveryDatabase(t *testing.T) {
	big := make([]byte, 3*pieceSize+17)
	rand.New(rand.NewSource(1)).Read(big)
	src := &streamDB{data: map[string][]byte{"b_main": big, "analytics": []byte("events"), "z": make([]byte, pieceSize)}}
	raw := exported(t, src, "b_main")

	dst := &streamDB{data: map[string][]byte{"c_main": nil}}
	in := bytes.NewReader(raw)
	if err := dst.stream("c_main").Import(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if in.Len() != 0 {
		t.Errorf("%d bytes are not read: the CLI that sends them gets an error", in.Len())
	}
	want := map[string][]byte{"c_main": big, "analytics": []byte("events"), "z": make([]byte, pieceSize)}
	if !reflect.DeepEqual(dst.data, want) {
		t.Errorf("the copy has %d databases with other data", len(dst.data))
	}
	// Nothing is loaded before the instance answers and every database is
	// known to be empty, and each is loaded once.
	if got, want := strings.Join(dst.calls, ","), "ready,empty c_main,empty analytics,empty z,url restore c_main,url restore analytics,url restore z"; got != want {
		t.Errorf("calls %s\nwant  %s", got, want)
	}
}

// The privileges and settings in a dump name the login of the source, and only the export
// knows it.
func TestStreamCarriesTheLogin(t *testing.T) {
	for _, login := range []string{"app_1", ""} {
		src := &streamDB{data: map[string][]byte{"b_main": []byte("a dump")}}
		s := src.stream("b_main")
		s.Login = login
		var raw bytes.Buffer
		if err := s.Export(context.Background(), &raw); err != nil {
			t.Fatal(err)
		}
		// An export without one is that of an older plugin.
		if strings.Contains(raw.String(), `"login"`) != (login != "") {
			t.Errorf("login %q: export.json has it: %v", login, login == "")
		}
		dst := &streamDB{data: map[string][]byte{"c_main": nil}}
		s = dst.stream("c_main")
		s.Source = func(login string) { dst.calls = append(dst.calls, "login "+login) }
		if err := s.Import(context.Background(), &raw); err != nil {
			t.Fatal(err)
		}
		if got, want := strings.Join(dst.calls, ","), "ready,empty c_main,login "+login+",url restore c_main"; got != want {
			t.Errorf("calls %s\nwant  %s", got, want)
		}
	}
}

func TestStreamExportFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		d    *streamDB
		want string
	}{
		{"a name that the import cannot create", &streamDB{data: map[string][]byte{"main": []byte("a"), "my shop": []byte("b")}}, `"my shop"`},
		// Postgres has a database "Postgres" next to its own postgres.
		{"a name of the engine", &streamDB{data: map[string][]byte{"main": []byte("a"), "System": []byte("b")}}, `"System"`},
		{"a name that starts with a space", &streamDB{data: map[string][]byte{"main": []byte("a"), "shop": []byte("b"), " shop": []byte("c")}}, `" shop"`},
		{"a dump that fails", &streamDB{data: map[string][]byte{"main": []byte("a")}, dumpErr: errors.New("permission denied")}, "main: permission denied"},
		{"no dump", &streamDB{data: map[string][]byte{"main": nil}}, "main: the dump is empty"},
		{"the login does not see its own database", &streamDB{data: map[string][]byte{"other": []byte("a")}}, "does not see its database main"},
	} {
		var b bytes.Buffer
		err := tc.d.stream("main").Export(context.Background(), &b)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.name, err)
		}
		dst := &streamDB{data: map[string][]byte{}}
		if err := dst.stream("main").Import(context.Background(), &b); err == nil {
			t.Errorf("%s: what was written before the failure can be imported", tc.name)
		}
	}
}

// What cannot be imported is found before the first byte of a long dump.
func TestStreamExportChecksEveryDatabaseFirst(t *testing.T) {
	d := &streamDB{data: map[string][]byte{"main": []byte("a"), "shop": []byte("b")}}
	s := d.stream("main")
	var checked []string
	s.Check = func(_ context.Context, name string) error {
		checked = append(checked, name)
		if name == "shop" {
			return errors.New("it has a subscription")
		}
		return nil
	}
	var b bytes.Buffer
	err := s.Export(context.Background(), &b)
	if err == nil || !strings.Contains(err.Error(), "shop: it has a subscription") {
		t.Errorf("error %v", err)
	}
	if b.Len() != 0 || len(d.calls) != 0 || !slices.Equal(checked, []string{"main", "shop"}) {
		t.Errorf("%d bytes are written, calls %v, checked %v", b.Len(), d.calls, checked)
	}
}

// A stream that is cut off anywhere does not import. The database that it ends
// in is not reported as loaded.
func TestStreamCutOff(t *testing.T) {
	raw := exported(t, &streamDB{data: map[string][]byte{"main": bytes.Repeat([]byte("x"), 1500), "second": bytes.Repeat([]byte("y"), 700)}}, "main")
	end := bytes.LastIndex(raw, []byte(streamEnd))
	for n := 0; n <= end; n += 100 {
		dst := &streamDB{data: map[string][]byte{}}
		if err := dst.stream("main").Import(context.Background(), bytes.NewReader(raw[:n])); err == nil {
			t.Errorf("%d of %d bytes: no error", n, len(raw))
		}
		if len(dst.data["second"]) != 0 && len(dst.data["second"]) != 700 {
			t.Errorf("%d of %d bytes: half of a database is loaded", n, len(raw))
		}
	}
}

func TestStreamImportRefuses(t *testing.T) {
	raw := exported(t, &streamDB{data: map[string][]byte{"main": []byte("a"), "shop": []byte("b")}}, "main")
	entries := func(list ...string) []byte {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		for i := 0; i < len(list); i += 2 {
			if err := tw.WriteHeader(&tar.Header{Name: list[i], Size: int64(len(list[i+1])), Mode: 0600}); err != nil {
				t.Fatal(err)
			}
			io.WriteString(tw, list[i+1])
		}
		tw.Close()
		return b.Bytes()
	}
	head := func(names ...string) string {
		return fmt.Sprintf(`{"version":1,"databases":["%s"]}`, strings.Join(names, `","`))
	}
	for _, tc := range []struct {
		name string
		raw  []byte
		have map[string][]byte
		main string
		want string
	}{
		{"a main database with data", raw, map[string][]byte{"main": []byte("mine")}, "main", "it has tables"},
		{"a second database with data", raw, map[string][]byte{"shop": []byte("mine")}, "main", "it has tables"},
		{"a second database with the name of the new main one", raw, nil, "shop", "shop"},
		{"no export", []byte("PGDMP..."), nil, "main", "not an export"},
		{"another archive", entries("app.json", "{}"), nil, "main", "not an export"},
		{"a newer version", entries(streamHead, `{"version":2,"databases":["main"]}`), nil, "main", "newer"},
		{"no database", entries(streamHead, `{"version":1}`), nil, "main", "no database"},
		{"a system database", entries(streamHead, head("main", "system")), nil, "main", "system"},
		{"a name that cannot be created", entries(streamHead, head("main", "my shop")), nil, "main", "my shop"},
		{"a list of databases without an end", entries(streamHead, strings.Repeat(" ", maxStreamHead)+head("main")), nil, "main", streamHead},
		{"a name twice", entries(streamHead, head("main", "a", "a")), nil, "main", `"a"`},
		{"a piece is missing", entries(streamHead, head("main"), piece(0, 0), "a", piece(0, 2), "b", streamEnd, ""), nil, "main", "unexpected"},
		{"a database is missing", entries(streamHead, head("main", "b"), piece(0, 0), "a", streamEnd, ""), nil, "main", "unexpected"},
		{"a database too many", entries(streamHead, head("main"), piece(0, 0), "a", piece(1, 0), "a", streamEnd, ""), nil, "main", "unexpected"},
	} {
		if tc.have == nil {
			tc.have = map[string][]byte{}
		}
		before := len(tc.have)
		dst := &streamDB{data: tc.have}
		err := dst.stream(tc.main).Import(context.Background(), bytes.NewReader(tc.raw))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want %q", tc.name, err, tc.want)
		}
		if !strings.Contains(tc.name, "missing") && !strings.Contains(tc.name, "too many") &&
			(len(dst.data) != before || slices.ContainsFunc(dst.calls, func(c string) bool { return strings.Contains(c, "restore") })) {
			t.Errorf("%s: something was loaded: %v", tc.name, dst.calls)
		}
	}
}

// A client that ends before it read its dump did not load it, whatever it says.
func TestStreamImportReadsTheWholeDump(t *testing.T) {
	raw := exported(t, &streamDB{data: map[string][]byte{"main": bytes.Repeat([]byte("x"), 1500), "z": []byte("b")}}, "main")
	d := &streamDB{data: map[string][]byte{}}
	s := d.stream("main")
	s.Dump = earlyDump{d}
	if err := s.Import(context.Background(), bytes.NewReader(raw[:1200])); err == nil {
		t.Error("a cut-off dump is loaded")
	}
	if err := s.Import(context.Background(), bytes.NewReader(raw)); err != nil {
		t.Errorf("a whole one: %v", err)
	}
}

type earlyDump struct{ *streamDB }

func (earlyDump) RestoreDatabase(_ context.Context, _, _ string, r io.Reader) error {
	_, err := io.ReadFull(r, make([]byte, 1))
	return err
}

// Some engines name their own databases apart from the names that are valid.
func TestStreamImportDoesNotTouchTheDatabasesOfTheEngine(t *testing.T) {
	raw := exported(t, &streamDB{data: map[string][]byte{"main": []byte("a"), "admin": []byte("b")}}, "main")
	d := &streamDB{data: map[string][]byte{}}
	s := d.stream("main")
	s.Policy = PolicyFuncs{Valid: ValidCatalogName, Ignore: func(name string) bool { return name == "admin" }}
	if err := s.Import(context.Background(), bytes.NewReader(raw)); err == nil || len(d.calls) != 0 {
		t.Errorf("error %v, calls %v", err, d.calls)
	}
}

// A policy that takes every name does not let a crafted export use one.
func TestStreamImportTakesNoNameOfAPath(t *testing.T) {
	raw := exported(t, &streamDB{data: map[string][]byte{"main": []byte("a"), "shop": []byte("b")}}, "main")
	raw = bytes.Replace(raw, []byte(`"shop"`), []byte(`"../s"`), 1)
	d := &streamDB{data: map[string][]byte{}}
	s := d.stream("main")
	s.Policy = PolicyFuncs{Valid: func(string) error { return nil }}
	if err := s.Import(context.Background(), bytes.NewReader(raw)); err == nil || !strings.Contains(err.Error(), "../s") || len(d.calls) != 0 {
		t.Errorf("error %v, calls %v", err, d.calls)
	}
}

func TestStreamImportWaits(t *testing.T) {
	raw := exported(t, &streamDB{data: map[string][]byte{"main": []byte("a")}}, "main")
	d := &streamDB{data: map[string][]byte{}}
	s := d.stream("main")
	s.Ready = func(context.Context) error { return errors.New("it does not answer") }
	if err := s.Import(context.Background(), bytes.NewReader(raw)); err == nil || len(d.calls) != 0 {
		t.Errorf("error %v, calls %v", err, d.calls)
	}
}

package backup

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

// Archive is a cluster backup for a restore. Files can be read in any order.
type Archive struct {
	f       *os.File
	content io.ReadSeeker
	tr      *tar.Reader
	// MasterKeyID is the secrets key that a restore needs, "" for none.
	MasterKeyID string
	// Files are the names of the files. Check fills it.
	Files []string
}

// OpenArchive opens a backup, with keys when it is encrypted. A key that is missing is a
// *secretbox.MissingKeyError.
func OpenArchive(name string, keys secretbox.Wrapper) (*Archive, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, fmt.Errorf("error opening backup file: %w", err)
	}
	a := &Archive{f: f, content: f}
	if err := a.open(keys); err != nil {
		f.Close()
		return nil, err
	}
	return a, nil
}

func (a *Archive) open(keys secretbox.Wrapper) (err error) {
	if a.MasterKeyID, err = secretbox.FileMasterKeyID(a.f); err != nil {
		return fmt.Errorf("error opening backup file: %w", err)
	}
	if a.MasterKeyID != "" {
		fi, err := a.f.Stat()
		if err != nil {
			return err
		}
		if a.content, err = secretbox.OpenFile(a.f, fi.Size(), keys); err != nil {
			return fmt.Errorf("error opening backup file: %w", err)
		}
	}
	a.tr = tar.NewReader(a.content)
	return nil
}

func (a *Archive) Close() error { return a.f.Close() }

// File is the content of the file name, decompressed for a .gz file. It is good until the
// next call.
func (a *Archive) File(name string) (io.Reader, error) {
	rewound := false
	for {
		header, err := a.tr.Next()
		if err == io.EOF && !rewound {
			if err := a.rewind(); err != nil {
				return nil, err
			}
			rewound = true
			continue
		} else if err != nil {
			return nil, fmt.Errorf("error finding %s in backup file: %w", name, err)
		}
		if path.Base(header.Name) == name {
			return a.decompressed(name)
		}
	}
}

func (a *Archive) rewind() error {
	if _, err := a.content.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("error seeking in backup file: %w", err)
	}
	a.tr = tar.NewReader(a.content)
	return nil
}

func (a *Archive) decompressed(name string) (io.Reader, error) {
	if !strings.HasSuffix(name, ".gz") {
		return a.tr, nil
	}
	r, err := gzip.NewReader(a.tr)
	if err != nil {
		return nil, fmt.Errorf("error opening %s from backup file: %w", name, err)
	}
	return r, nil
}

// Check reads the whole backup before a restore changes anything: it finds a file that was
// changed or cut off, and the key that the values in the database need. A backup in clear
// text can have such values, when an older flynn-host has made it.
func (a *Archive) Check() error {
	if err := a.rewind(); err != nil {
		return err
	}
	a.Files = nil
	var controllerDB string
	for {
		header, err := a.tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("error reading backup file: %w", err)
		}
		name := path.Base(header.Name)
		a.Files = append(a.Files, name)
		r, err := a.decompressed(name)
		if err != nil {
			return err
		}
		switch name {
		case "flynn.json":
			var data map[string]*ct.ExpandedFormation
			if err := json.NewDecoder(r).Decode(&data); err != nil {
				return fmt.Errorf("error decoding backup data: %w", err)
			}
			if c := data["controller"]; c != nil && c.Release != nil {
				controllerDB = c.Release.Env["PGDATABASE"]
			}
		case "postgres.sql.gz":
			ids, err := dumpMasterKeyIDs(r, controllerDB)
			if err != nil {
				return fmt.Errorf("error reading %s from backup file: %w", name, err)
			}
			for _, id := range ids {
				if a.MasterKeyID != "" && a.MasterKeyID != id {
					return fmt.Errorf("the backup needs the secrets keys %s and %s: it was made while the key was changed, and cannot be restored", a.MasterKeyID, id)
				}
				a.MasterKeyID = id
			}
		}
		if _, err := io.Copy(io.Discard, r); err != nil {
			return fmt.Errorf("error reading %s from backup file: %w", name, err)
		}
	}
	return nil
}

// dumpMasterKeyIDs reads secrets_data_keys of the controller in a pg_dumpall: the master keys
// of the data keys that values need.
func dumpMasterKeyIDs(r io.Reader, controllerDB string) (ids []string, err error) {
	const table = "COPY public.secrets_data_keys ("
	inDB := false
	var columns []string
	err = dumpLines(r, func(line string) error {
		switch {
		case columns != nil:
			if line == `\.` {
				columns = nil
				return nil
			}
			fields := strings.Split(line, "\t")
			id, retired := slices.Index(columns, "master_key_id"), slices.Index(columns, "retired_at")
			if len(fields) != len(columns) || id < 0 || retired < 0 {
				return errors.New("the table secrets_data_keys has an unknown form")
			}
			if fields[retired] == `\N` {
				ids = append(ids, fields[id])
			}
		case strings.HasPrefix(line, `\connect `):
			inDB = connectsTo(line, controllerDB)
		case inDB && strings.HasPrefix(line, table):
			list, _, _ := strings.Cut(line[len(table):], ")")
			columns = strings.Split(list, ", ")
		}
		return nil
	})
	return ids, err
}

// connectsTo reads a line of pg_dumpall, which quotes a name only when it must.
func connectsTo(line, db string) bool {
	name := strings.TrimPrefix(line, `\connect `)
	name = strings.TrimPrefix(name, "-reuse-previous=on ")
	return name == db || name == `"`+db+`"` || name == `"dbname='`+db+`'"`
}

// dumpLines calls fn with the start of each line. A row can be longer than the memory.
func dumpLines(r io.Reader, fn func(line string) error) error {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadSlice('\n')
		if len(line) > 0 {
			if ferr := fn(string(bytes.TrimRight(line, "\r\n"))); ferr != nil {
				return ferr
			}
		}
		for err == bufio.ErrBufferFull {
			_, err = br.ReadSlice('\n')
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

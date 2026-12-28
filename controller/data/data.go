package data

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/shutdown"
	"github.com/randy-girard/flynn/pkg/typeconv"
)

var ErrNotFound = ct.ErrNotFound
var logger = log15.New("component", "controller/data")

const DEFAULT_PAGE_SIZE = 1000

type PageToken struct {
	CursorID *string
	Size     int
}

// ParsePageToken decodes a PageToken from a string of the format
// '<cursorID>:<size>'
func ParsePageToken(tokenStr string) (*PageToken, error) {
	token := &PageToken{}
	if tokenStr == "" {
		token.Size = DEFAULT_PAGE_SIZE
		return token, nil
	}
	parts := strings.SplitN(tokenStr, ":", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("error parsing pageToken %q: expected two colon separated parts, got %d", tokenStr, len(parts))
	}
	if parts[0] != "" {
		token.CursorID = &parts[0]
	}
	if parts[1] != "" && parts[1] != "0" {
		token.Size, _ = strconv.Atoi(parts[1])
	}
	if token.Size == 0 {
		token.Size = DEFAULT_PAGE_SIZE
	}
	return token, nil
}

// Cursor converts the microseconds since the unix epoch stored in CursorID to
// a time.Time
func (t *PageToken) Cursor() (*time.Time, error) {
	if t == nil || t.CursorID == nil {
		return nil, nil
	}
	i, err := strconv.ParseInt(*t.CursorID, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("error parsing cursorID %q: %s", *t.CursorID, err)
	}
	return typeconv.TimePtr(time.Unix(i/1000000, i%1000000*1000)), nil

}

func (t *PageToken) String() string {
	if t == nil {
		return ""
	}
	var cursorID string
	if t.CursorID != nil {
		cursorID = *t.CursorID
	}
	return fmt.Sprintf("%s:%d", cursorID, t.Size)
}

// toCursorID returns the given time as the number of microseconds since the
// unix epoch
func toCursorID(t *time.Time) *string {
	if t == nil {
		return nil
	}
	return typeconv.StringPtr(strconv.FormatInt(t.UnixNano()/1000, 10))
}

type rowQueryer interface {
	QueryRow(query string, args ...interface{}) postgres.Scanner
}

// idleTxTimeout is far more than any transaction of the controller waits between two
// statements. One that was forgotten ends then, with its locks (CORE-22-F2).
const idleTxTimeout = 5 * time.Minute

// Conf is how the web and worker processes of the controller open their database.
func Conf() *postgres.Conf {
	conf := postgres.ConfFromEnv()
	conf.IdleTxTimeout = idleTxTimeout
	conf.AppName = secretsAppName
	return conf
}

func OpenAndMigrateDB(conf *postgres.Conf) *postgres.DB {
	conf.AppName = secretsAppName
	db := postgres.Wait(conf, nil)

	if err := MigrateDB(db); err != nil {
		shutdown.Fatal(err)
	}

	// Reconnect, preparing statements now that schema is migrated
	db.Close()
	db = postgres.Wait(conf, PrepareStatements)

	return db
}

// eventDB is the database, or the transaction that the event belongs to.
type eventDB interface {
	rowQueryer
	Exec(query string, args ...interface{}) error
}

func CreateEvent(db eventDB, e *ct.Event, data interface{}) error {
	var id interface{}
	if secretEventTypes[e.ObjectType] {
		tx, ok := db.(*postgres.DBTx)
		if !ok {
			return createSecretEvent(db.(*postgres.DB), e, data)
		}
		var err error
		if id, data, err = sealEventData(tx, data); err != nil {
			return err
		}
	}
	args := []interface{}{e.ObjectID, string(e.ObjectType), data}
	fields := []string{"object_id", "object_type", "data"}
	if id != nil {
		fields = append(fields, "event_id")
		args = append(args, id)
	}
	if e.AppID != "" {
		fields = append(fields, "app_id")
		args = append(args, e.AppID)
	}
	if e.UniqueID != "" {
		fields = append(fields, "unique_id")
		args = append(args, e.UniqueID)
	}
	if e.Op != "" {
		fields = append(fields, "op")
		args = append(args, e.Op)
	}
	query := "INSERT INTO events ("
	for i, n := range fields {
		if i > 0 {
			query += ","
		}
		query += n
	}
	query += ") VALUES ("
	for i := range fields {
		if i > 0 {
			query += ","
		}
		query += fmt.Sprintf("$%d", i+1)
	}
	query += ")"
	return db.Exec(query, args...)
}

// createSecretEvent is CreateEvent for an event that has no other transaction.
func createSecretEvent(db *postgres.DB, e *ct.Event, data interface{}) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := CreateEvent(tx, e, data); err != nil {
		return err
	}
	return tx.Commit()
}

// sealEventData is the data of an event as it is stored. A sealed one is for one row, so it
// comes with the id of the event. id is nil for a clear one.
func sealEventData(tx *postgres.DBTx, data interface{}) (id, stored interface{}, err error) {
	w, err := newSealer(tx)
	if err != nil || !w.sealed() {
		return nil, data, err
	}
	var next int64
	if err := tx.QueryRow("SELECT nextval('event_ids')").Scan(&next); err != nil {
		return nil, nil, err
	}
	stored, err = w.json(secretEventData, eventRow(next), data)
	return next, stored, err
}

func eventRow(id int64) string { return strconv.FormatInt(id, 10) }

func split(s string, sep string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, sep)
}

func splitPGStringArray(s string) []string {
	return split(s[1:len(s)-1], ",")
}

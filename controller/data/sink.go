package data

import (
	"fmt"
	"time"

	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
)

type SinkRepo struct {
	db   *postgres.DB
	mark bool
}

// MarkUnreadable is like RouteRepo.MarkUnreadable: a list has a sink that cannot be read with
// Unreadable and no config.
func (r *SinkRepo) MarkUnreadable() *SinkRepo { return &SinkRepo{db: r.db, mark: true} }

func NewSinkRepo(db *postgres.DB) *SinkRepo {
	return &SinkRepo{
		db: db,
	}
}

func (r *SinkRepo) Add(s *ct.Sink) error {
	if s.ID == "" {
		s.ID = random.UUID()
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	if err := holdForSink(tx, s); err != nil {
		tx.Rollback()
		return err
	}
	var config interface{} // NULL
	if s.Config != nil {
		if config, err = sealOne(tx, secretSinkConfig, s.ID, s.Config); err != nil {
			tx.Rollback()
			return err
		}
	}
	var appID *string
	if s.AppID != "" {
		appID = &s.AppID
	}
	err = tx.QueryRow("sink_insert", s.ID, s.Kind, config, appID).Scan(&s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		tx.Rollback()
		return err
	}
	// create sink event
	if err := CreateEvent(tx, &ct.Event{
		AppID:      s.AppID,
		ObjectID:   s.ID,
		ObjectType: ct.EventTypeSink,
	}, s); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// holdForSink checks that the app of the sink is there and can have one more.
func holdForSink(tx *postgres.DBTx, s *ct.Sink) error {
	if s.AppID == "" {
		return nil
	}
	var n int64
	if err := tx.QueryRow("app_hold_sinks", s.AppID).Scan(&n); err == pgx.ErrNoRows {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if s.Kind != ct.SinkKindAppSyslog {
		return nil
	}
	if err := tx.QueryRow("sink_count_app", s.AppID, s.Kind).Scan(&n); err != nil {
		return err
	}
	if n >= ct.MaxAppSinks {
		return ct.ValidationError{Message: fmt.Sprintf("the app has %d log sinks, and no more are possible: remove one first", n)}
	}
	return nil
}

func scanSinks(secrets secretReader, rows *pgx.Rows) ([]*ct.Sink, error) {
	var sinks []*ct.Sink
	for rows.Next() {
		sink, err := scanSink(secrets, rows)
		if err != nil {
			return nil, err
		}
		sinks = append(sinks, sink)
	}
	return sinks, rows.Err()
}

func scanSink(secrets secretReader, s postgres.Scanner) (*ct.Sink, error) {
	sink := &ct.Sink{}
	var config []byte
	var appID *string
	err := s.Scan(&sink.ID, &sink.Kind, &config, &appID, &sink.CreatedAt, &sink.UpdatedAt)
	if err != nil {
		if err == pgx.ErrNoRows {
			err = ErrNotFound
		}
		return nil, err
	}
	if err := secrets.openJSON(secretSinkConfig, sink.ID, config, &sink.Config); err != nil {
		return nil, err
	}
	sink.Unreadable = secrets.unreadable()
	if appID != nil {
		sink.AppID = *appID
	}
	return sink, err
}

func (r *SinkRepo) Get(id string) (*ct.Sink, error) {
	row := r.db.QueryRow("sink_select", id)
	return scanSink(secretsOf(r.db), row)
}

func (r *SinkRepo) List() ([]*ct.Sink, error) {
	rows, err := r.db.Query("sink_list")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSinks(newSecretReader(r.db, r.mark), rows)
}

// ListApp is the sinks of an app.
func (r *SinkRepo) ListApp(appID string) ([]*ct.Sink, error) {
	rows, err := r.db.Query("sink_list_app", appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSinks(newSecretReader(r.db, r.mark), rows)
}

// ListSince is the first list of the sink stream, bounded on the server by
// streamListTimeout.
func (r *SinkRepo) ListSince(since time.Time) ([]*ct.Sink, error) {
	tx, err := beginBoundedRead(r.db, streamListTimeout)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query("sink_list_since", since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSinks(newSecretReader(r.db, r.mark), rows)
}

func (r *SinkRepo) Remove(id string) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	if err := deleteSinks(tx, "sink_delete", id); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// DeleteAppSinks deletes all sinks of an app, also those that a cluster admin made for it.
func DeleteAppSinks(tx *postgres.DBTx, appID string) error {
	return deleteSinks(tx, "sink_delete_app", appID)
}

// deleteSinks writes an event for each sink that the query deletes. It has the time of the
// deletion, because the stream leaves out what is older than its first list, and no config: that
// is a secret, and nobody needs it any more.
func deleteSinks(tx *postgres.DBTx, query, id string) error {
	rows, err := tx.Query(query, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	var sinks []*ct.Sink
	for rows.Next() {
		sink := &ct.Sink{}
		var appID *string
		if err := rows.Scan(&sink.ID, &sink.Kind, &appID, &sink.CreatedAt, &sink.UpdatedAt); err != nil {
			return err
		}
		if appID != nil {
			sink.AppID = *appID
		}
		sinks = append(sinks, sink)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, sink := range sinks {
		if err := CreateEvent(tx, &ct.Event{
			AppID:      sink.AppID,
			ObjectID:   sink.ID,
			ObjectType: ct.EventTypeSinkDeletion,
		}, sink); err != nil {
			return err
		}
	}
	return nil
}

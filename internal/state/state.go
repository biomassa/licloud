// Package state keeps the sync record of every folder in one SQLite file. It
// is per computer and never inside a synced folder.
package state

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"

	"github.com/biomassa/licloud/internal/engine"
)

const schema = `
CREATE TABLE IF NOT EXISTS base (pair TEXT, key TEXT, hash TEXT, size INT, mtime INT, ctime INT, ino INT, hashed INT, etag TEXT, doc TEXT, PRIMARY KEY (pair, key)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS dirs (pair TEXT, key TEXT, PRIMARY KEY (pair, key)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS pending (pair TEXT, key TEXT, side TEXT, since INT, PRIMARY KEY (pair, key)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS large (pair TEXT, key TEXT, answer TEXT, PRIMARY KEY (pair, key)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS activity (id INTEGER PRIMARY KEY, at INT, pair TEXT, kind TEXT, key TEXT, detail TEXT);
PRAGMA user_version = 1;`

// DB is the state file.
type DB struct{ sql *sql.DB }

// Open opens or creates the file, readable only by this user.
func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	d, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=cache_size(-512)")
	if err != nil {
		return nil, err
	}
	d.SetMaxOpenConns(1)
	var version int
	if err := d.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		d.Close()
		return nil, fmt.Errorf("the state file is damaged: %w", err)
	}
	if version > 1 {
		d.Close()
		return nil, fmt.Errorf("the state file is from a newer version of licloud")
	}
	if _, err := d.Exec(schema); err != nil {
		d.Close()
		return nil, err
	}
	return &DB{d}, nil
}

// Close closes the file.
func (d *DB) Close() error { return d.sql.Close() }

// Pair returns the record of one folder.
func (d *DB) Pair(id string) engine.Store { return &pair{d.sql, id} }

// Drop forgets a folder.
func (d *DB) Drop(id string) error {
	for _, t := range []string{"base", "dirs", "pending", "large"} {
		if _, err := d.sql.Exec("DELETE FROM "+t+" WHERE pair = ?", id); err != nil {
			return err
		}
	}
	return nil
}

type pair struct {
	db *sql.DB
	id string
}

func (p *pair) rows(q string, each func(*sql.Rows) error) error {
	r, err := p.db.Query(q, p.id)
	if err != nil {
		return err
	}
	defer r.Close()
	for r.Next() {
		if err := each(r); err != nil {
			return err
		}
	}
	return r.Err()
}

func (p *pair) Load() (*engine.State, error) {
	s := engine.NewState()
	err := p.rows("SELECT key, hash, size, mtime, ctime, ino, hashed, etag, doc FROM base WHERE pair = ?", func(r *sql.Rows) error {
		b, ino := &engine.Base{}, int64(0)
		if err := r.Scan(&b.Key, &b.Hash, &b.Size, &b.Mtime, &b.Ctime, &ino, &b.HashedAt, &b.Etag, &b.DocID); err != nil {
			return err
		}
		b.Ino = uint64(ino)
		s.Base[b.Key] = b
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = p.rows("SELECT key FROM dirs WHERE pair = ?", func(r *sql.Rows) error {
		var k string
		err := r.Scan(&k)
		s.Dirs[k] = true
		return err
	})
	if err != nil {
		return nil, err
	}
	err = p.rows("SELECT key, side, since FROM pending WHERE pair = ?", func(r *sql.Rows) error {
		var d engine.Deletion
		err := r.Scan(&d.Key, &d.From, &d.Since)
		s.Pending[d.Key] = d
		return err
	})
	if err != nil {
		return nil, err
	}
	return s, p.rows("SELECT key, answer FROM large WHERE pair = ?", func(r *sql.Rows) error {
		var k string
		var a engine.Answer
		err := r.Scan(&k, &a)
		s.Large[k] = a
		return err
	})
}

func (p *pair) exec(q string, args ...any) error {
	_, err := p.db.Exec(q, append([]any{p.id}, args...)...)
	return err
}

func (p *pair) PutBase(b *engine.Base) error {
	return p.exec("INSERT OR REPLACE INTO base VALUES (?,?,?,?,?,?,?,?,?,?)", b.Key, b.Hash, b.Size, b.Mtime, b.Ctime, int64(b.Ino), b.HashedAt, b.Etag, b.DocID)
}
func (p *pair) DeleteBase(k string) error {
	return p.exec("DELETE FROM base WHERE pair = ? AND key = ?", k)
}
func (p *pair) PutDir(k string) error { return p.exec("INSERT OR REPLACE INTO dirs VALUES (?,?)", k) }
func (p *pair) DeleteDir(k string) error {
	return p.exec("DELETE FROM dirs WHERE pair = ? AND key = ?", k)
}

func (p *pair) SetPending(m map[string]engine.Deletion) error {
	tx, err := p.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM pending WHERE pair = ?", p.id); err != nil {
		return err
	}
	for _, d := range m {
		if _, err := tx.Exec("INSERT INTO pending VALUES (?,?,?,?)", p.id, d.Key, d.From, d.Since); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (p *pair) SetLarge(k string, a engine.Answer) error {
	if a == "" {
		return p.exec("DELETE FROM large WHERE pair = ? AND key = ?", k)
	}
	return p.exec("INSERT OR REPLACE INTO large VALUES (?,?,?)", k, a)
}

// Event is one line of the activity list.
type Event struct {
	At     int64  `json:"at"` // unix ms
	Pair   string `json:"folder"`
	Kind   string `json:"kind"`
	Key    string `json:"path"`
	Detail string `json:"detail,omitempty"`
}

// KeepEvents is how many events the activity list keeps.
const KeepEvents = 1000

// Log adds events and drops the oldest ones above KeepEvents.
func (d *DB) Log(events ...Event) error {
	if len(events) == 0 {
		return nil
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, e := range events {
		if _, err := tx.Exec("INSERT INTO activity (at, pair, kind, key, detail) VALUES (?,?,?,?,?)", e.At, e.Pair, e.Kind, e.Key, e.Detail); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("DELETE FROM activity WHERE id <= (SELECT max(id) FROM activity) - ?", KeepEvents); err != nil {
		return err
	}
	return tx.Commit()
}

// Recent returns the latest events, newest first.
func (d *DB) Recent(n int) ([]Event, error) {
	r, err := d.sql.Query("SELECT at, pair, kind, key, detail FROM activity ORDER BY id DESC LIMIT ?", n)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	out := []Event{}
	for r.Next() {
		var e Event
		if err := r.Scan(&e.At, &e.Pair, &e.Kind, &e.Key, &e.Detail); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, r.Err()
}

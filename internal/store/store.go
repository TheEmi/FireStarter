// Package store persists FireStarter state in SQLite. Entities are stored as JSON
// documents so the schema can evolve without migrations.
package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

type Store struct {
	db   *sql.DB
	mu   sync.Mutex // serialises writes; SQLite allows one writer anyway
	keys *keyring   // secret.key next to the database
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	schema := `
CREATE TABLE IF NOT EXISTS kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS sources (id TEXT PRIMARY KEY, data TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS apps (id TEXT PRIMARY KEY, data TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS deployments (id TEXT PRIMARY KEY, app_id TEXT NOT NULL, created_at INTEGER NOT NULL, data TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS deployments_app ON deployments(app_id, created_at);
CREATE TABLE IF NOT EXISTS sessions (token TEXT PRIMARY KEY, expires INTEGER NOT NULL);
`
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	return &Store{db: db, keys: newKeyring(path)}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func NewID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func RandomSecret(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- key/value ----

func (s *Store) GetKV(key string, v any) error {
	var raw string
	err := s.db.QueryRow(`SELECT value FROM kv WHERE key=?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(raw), v)
}

func (s *Store) PutKV(key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.Exec(`INSERT INTO kv(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, string(raw))
	return err
}

func (s *Store) Settings() Settings {
	st := DefaultSettings()
	_ = s.GetKV("settings", &st)
	return st
}

func (s *Store) SaveSettings(st Settings) error { return s.PutKV("settings", st) }

// ---- generic document helpers ----

func (s *Store) getDoc(table, id string, v any) error {
	var raw string
	err := s.db.QueryRow(`SELECT data FROM `+table+` WHERE id=?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(raw), v)
}

func (s *Store) putDoc(table, id string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.Exec(`INSERT INTO `+table+`(id,data) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, id, string(raw))
	return err
}

func (s *Store) deleteDoc(table, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM `+table+` WHERE id=?`, id)
	return err
}

func listDocs[T any](s *Store, table string) ([]T, error) {
	rows, err := s.db.Query(`SELECT data FROM ` + table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var v T
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ---- sources ----

func (s *Store) Source(id string) (Source, error) {
	var v Source
	return v, s.getDoc("sources", id, &v)
}
func (s *Store) PutSource(v Source) error     { return s.putDoc("sources", v.ID, v) }
func (s *Store) DeleteSource(id string) error { return s.deleteDoc("sources", id) }
func (s *Store) Sources() ([]Source, error) {
	v, err := listDocs[Source](s, "sources")
	sort.Slice(v, func(i, j int) bool { return v[i].Name < v[j].Name })
	return v, err
}

// ---- apps ----

func (s *Store) App(id string) (App, error) {
	var v App
	return v, s.getDoc("apps", id, &v)
}
func (s *Store) PutApp(v App) error { return s.putDoc("apps", v.ID, v) }
func (s *Store) Apps() ([]App, error) {
	v, err := listDocs[App](s, "apps")
	sort.Slice(v, func(i, j int) bool { return v[i].Name < v[j].Name })
	return v, err
}

// UpdateApp applies fn to the latest stored version of the app atomically with
// respect to other UpdateApp calls.
var appMu sync.Mutex

func (s *Store) UpdateApp(id string, fn func(*App)) (App, error) {
	appMu.Lock()
	defer appMu.Unlock()
	a, err := s.App(id)
	if err != nil {
		return a, err
	}
	fn(&a)
	return a, s.PutApp(a)
}

func (s *Store) DeleteApp(id string) error {
	s.mu.Lock()
	_, err := s.db.Exec(`DELETE FROM deployments WHERE app_id=?`, id)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.deleteDoc("apps", id)
}

// ---- deployments ----

func (s *Store) Deployment(id string) (Deployment, error) {
	var v Deployment
	return v, s.getDoc("deployments", id, &v)
}

func (s *Store) PutDeployment(v Deployment) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.Exec(`INSERT INTO deployments(id,app_id,created_at,data) VALUES(?,?,?,?)
ON CONFLICT(id) DO UPDATE SET data=excluded.data`, v.ID, v.AppID, v.CreatedAt.UnixNano(), string(raw))
	return err
}

func (s *Store) UpdateDeployment(id string, fn func(*Deployment)) (Deployment, error) {
	appMu.Lock()
	defer appMu.Unlock()
	d, err := s.Deployment(id)
	if err != nil {
		return d, err
	}
	fn(&d)
	return d, s.PutDeployment(d)
}

func (s *Store) Deployments(appID string, limit int) ([]Deployment, error) {
	q := `SELECT data FROM deployments`
	args := []any{}
	if appID != "" {
		q += ` WHERE app_id=?`
		args = append(args, appID)
	}
	q += ` ORDER BY created_at DESC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Deployment{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var d Deployment
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ---- sessions ----

func (s *Store) CreateSession(ttl time.Duration) (string, error) {
	tok := RandomSecret(32)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO sessions(token,expires) VALUES(?,?)`, tok, time.Now().Add(ttl).Unix())
	return tok, err
}

func (s *Store) ValidSession(tok string) bool {
	var exp int64
	if err := s.db.QueryRow(`SELECT expires FROM sessions WHERE token=?`, tok).Scan(&exp); err != nil {
		return false
	}
	return time.Now().Unix() < exp
}

func (s *Store) DeleteSession(tok string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.db.Exec(`DELETE FROM sessions WHERE token=? OR expires<?`, tok, time.Now().Unix())
}

// DeleteSessions signs everybody out.
func (s *Store) DeleteSessions() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM sessions`)
	return err
}

func (s *Store) DeleteDeployment(id string) error { return s.deleteDoc("deployments", id) }

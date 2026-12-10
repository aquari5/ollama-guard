package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Key is one API key. The plain token is shown once at creation; only its
// SHA-256 hash is stored.
type Key struct {
	ID        int64
	Name      string
	Prefix    string
	RPD       int64    // requests per day, 0 = unlimited
	TPD       int64    // tokens per day (prompt + completion), 0 = unlimited
	RPM       int64    // requests per minute, 0 = unlimited
	Models    []string // allowed model patterns ("*" wildcard), empty = all
	Admin     bool     // may pull/push/create/copy/delete models
	Revoked   bool
	ExpiresAt time.Time // zero = never
	CreatedAt time.Time
}

// Expired reports whether the key's expiry time has passed.
func (k *Key) Expired(now time.Time) bool {
	return !k.ExpiresAt.IsZero() && !now.Before(k.ExpiresAt)
}

// AllowsModel reports whether the key may use the named model.
// "llama3.2" also matches a pattern written for "llama3.2:latest" and back.
func (k *Key) AllowsModel(model string) bool {
	if len(k.Models) == 0 {
		return true
	}
	candidates := []string{model}
	if strings.HasSuffix(model, ":latest") {
		candidates = append(candidates, strings.TrimSuffix(model, ":latest"))
	} else if !strings.Contains(model, ":") {
		candidates = append(candidates, model+":latest")
	}
	for _, p := range k.Models {
		for _, c := range candidates {
			if wildcardMatch(p, c) {
				return true
			}
		}
	}
	return false
}

// wildcardMatch matches s against a pattern where '*' stands for any run of
// characters (including '/' and ':'). Everything else is literal.
func wildcardMatch(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(s, mid)
		if i < 0 {
			return false
		}
		s = s[i+len(mid):]
	}
	return strings.HasSuffix(s, parts[len(parts)-1])
}

type UsageRow struct {
	TS               time.Time
	KeyID            int64
	KeyName          string
	Method           string
	Path             string
	Model            string
	Status           int
	PromptTokens     int64
	CompletionTokens int64
	DurationMS       int64
}

type Store struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS keys (
	id         INTEGER PRIMARY KEY,
	name       TEXT NOT NULL UNIQUE,
	prefix     TEXT NOT NULL,
	hash       TEXT NOT NULL UNIQUE,
	rpd        INTEGER NOT NULL DEFAULT 0,
	tpd        INTEGER NOT NULL DEFAULT 0,
	rpm        INTEGER NOT NULL DEFAULT 0,
	models     TEXT NOT NULL DEFAULT '',
	admin      INTEGER NOT NULL DEFAULT 0,
	revoked    INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS usage (
	id                INTEGER PRIMARY KEY,
	ts                INTEGER NOT NULL,
	key_id            INTEGER NOT NULL,
	method            TEXT NOT NULL,
	path              TEXT NOT NULL,
	model             TEXT NOT NULL,
	status            INTEGER NOT NULL,
	prompt_tokens     INTEGER NOT NULL,
	completion_tokens INTEGER NOT NULL,
	duration_ms       INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS usage_key_ts ON usage(key_id, ts);
CREATE TABLE IF NOT EXISTS sessions (
	hash       TEXT PRIMARY KEY,
	expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS settings (
	name  TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`

func (s *Store) Setting(name string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE name = ?`, name).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *Store) SetSetting(name, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings (name, value) VALUES (?, ?)
		ON CONFLICT(name) DO UPDATE SET value = excluded.value`, name, value)
	return err
}

// TotalKeys counts keys ever created, revoked ones included.
func (s *Store) TotalKeys() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM keys`).Scan(&n)
	return n, err
}

// randomSecret returns n random bytes as hex.
func randomSecret(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func OpenStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init database %s: %w", path, err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("upgrade database %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// migrate adds columns introduced after v0.1 to older databases.
func migrate(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(keys)`)
	if err != nil {
		return err
	}
	cols := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		cols[name] = true
	}
	rows.Close()
	if !cols["expires_at"] {
		if _, err := db.Exec(`ALTER TABLE keys ADD COLUMN expires_at INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	return nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

var ErrKeyExists = errors.New("a key with this name already exists")

// CreateKey stores a new key and returns the plain token (shown only once).
func (s *Store) CreateKey(k Key) (string, error) {
	k.Name = strings.TrimSpace(k.Name)
	if k.Name == "" {
		return "", errors.New("key name is empty")
	}
	if k.RPD < 0 || k.TPD < 0 || k.RPM < 0 {
		return "", errors.New("limits cannot be negative")
	}
	secret, err := randomSecret(20)
	if err != nil {
		return "", err
	}
	token := "og_" + secret
	// A revoked key keeps its usage history but gives up its name, so the
	// name can be used again ("alice" leaves, a new "alice" arrives).
	if _, err := s.db.Exec(`UPDATE keys SET name = name || ' (revoked #' || id || ')' WHERE name = ? AND revoked = 1`, k.Name); err != nil {
		return "", err
	}
	_, err = s.db.Exec(`INSERT INTO keys (name, prefix, hash, rpd, tpd, rpm, models, admin, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		k.Name, token[:9], hashToken(token), k.RPD, k.TPD, k.RPM,
		strings.Join(k.Models, ","), boolInt(k.Admin), unixOrZero(k.ExpiresAt), time.Now().Unix())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return "", ErrKeyExists
		}
		return "", err
	}
	return token, nil
}

const keyCols = `id, name, prefix, rpd, tpd, rpm, models, admin, revoked, expires_at, created_at`

func scanKey(sc interface{ Scan(...any) error }) (*Key, error) {
	var k Key
	var models string
	var admin, revoked int
	var created, expires int64
	if err := sc.Scan(&k.ID, &k.Name, &k.Prefix, &k.RPD, &k.TPD, &k.RPM, &models, &admin, &revoked, &expires, &created); err != nil {
		return nil, err
	}
	if models != "" {
		for _, m := range strings.Split(models, ",") {
			if m = strings.TrimSpace(m); m != "" {
				k.Models = append(k.Models, m)
			}
		}
	}
	k.Admin, k.Revoked = admin == 1, revoked == 1
	k.CreatedAt = time.Unix(created, 0)
	if expires > 0 {
		k.ExpiresAt = time.Unix(expires, 0)
	}
	return &k, nil
}

// KeyByToken returns the key for a plain token, or nil if unknown.
func (s *Store) KeyByToken(token string) (*Key, error) {
	k, err := scanKey(s.db.QueryRow(`SELECT `+keyCols+` FROM keys WHERE hash = ?`, hashToken(token)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return k, err
}

func (s *Store) ListKeys() ([]*Key, error) {
	rows, err := s.db.Query(`SELECT ` + keyCols + ` FROM keys ORDER BY revoked, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Key
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Store) CountActiveKeys() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM keys WHERE revoked = 0`).Scan(&n)
	return n, err
}

func (s *Store) RevokeKey(name string) error {
	res, err := s.db.Exec(`UPDATE keys SET revoked = 1 WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("no key named %q", name)
	}
	return nil
}

// UsageSince returns the number of requests and tokens a key used since t.
func (s *Store) UsageSince(keyID int64, t time.Time) (reqs, tokens int64, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(prompt_tokens + completion_tokens), 0)
		FROM usage WHERE key_id = ? AND ts >= ?`, keyID, t.UnixMilli()).Scan(&reqs, &tokens)
	return
}

func (s *Store) LogUsage(u UsageRow) error {
	_, err := s.db.Exec(`INSERT INTO usage (ts, key_id, method, path, model, status, prompt_tokens, completion_tokens, duration_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.TS.UnixMilli(), u.KeyID, u.Method, u.Path, u.Model, u.Status, u.PromptTokens, u.CompletionTokens, u.DurationMS)
	return err
}

func (s *Store) RecentUsage(limit int) ([]UsageRow, error) {
	rows, err := s.db.Query(`SELECT u.ts, u.key_id, COALESCE(k.name, '?'), u.method, u.path, u.model, u.status,
		u.prompt_tokens, u.completion_tokens, u.duration_ms
		FROM usage u LEFT JOIN keys k ON k.id = u.key_id ORDER BY u.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageRow
	for rows.Next() {
		var u UsageRow
		var ts int64
		if err := rows.Scan(&ts, &u.KeyID, &u.KeyName, &u.Method, &u.Path, &u.Model, &u.Status,
			&u.PromptTokens, &u.CompletionTokens, &u.DurationMS); err != nil {
			return nil, err
		}
		u.TS = time.UnixMilli(ts)
		out = append(out, u)
	}
	return out, rows.Err()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// dayStart is the start of the current quota day (UTC midnight).
func dayStart(now time.Time) time.Time {
	y, m, d := now.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// PruneUsage deletes usage rows older than t and returns how many went.
func (s *Store) PruneUsage(t time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM usage WHERE ts < ?`, t.UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// LastUsed returns the time of each key's most recent request.
func (s *Store) LastUsed() (map[int64]time.Time, error) {
	rows, err := s.db.Query(`SELECT key_id, MAX(ts) FROM usage GROUP BY key_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]time.Time{}
	for rows.Next() {
		var id, ts int64
		if err := rows.Scan(&id, &ts); err != nil {
			return nil, err
		}
		out[id] = time.UnixMilli(ts)
	}
	return out, rows.Err()
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// KeyByName returns the active (not revoked) key with this name, or nil.
func (s *Store) KeyByName(name string) (*Key, error) {
	k, err := scanKey(s.db.QueryRow(`SELECT `+keyCols+` FROM keys WHERE name = ? AND revoked = 0`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return k, err
}

// UpdateKey changes the limits, models, admin flag and expiry of an active
// key. The key itself (the secret) stays the same, so apps keep working.
func (s *Store) UpdateKey(k Key) error {
	if k.RPD < 0 || k.TPD < 0 || k.RPM < 0 {
		return errors.New("limits cannot be negative")
	}
	res, err := s.db.Exec(`UPDATE keys SET rpd = ?, tpd = ?, rpm = ?, models = ?, admin = ?, expires_at = ?
		WHERE name = ? AND revoked = 0`,
		k.RPD, k.TPD, k.RPM, strings.Join(k.Models, ","), boolInt(k.Admin), unixOrZero(k.ExpiresAt), k.Name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("no active key named %q", k.Name)
	}
	return nil
}

// parseExpiry accepts "", "never", "7d", "12h", "2w" or a date "2027-01-31"
// (end of that day, UTC). It returns the zero time for "never".
func parseExpiry(s string, now time.Time) (time.Time, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || s == "never" || s == "0" {
		return time.Time{}, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.Add(24*time.Hour - time.Second), nil
	}
	if len(s) >= 2 {
		n, err := strconv.Atoi(s[:len(s)-1])
		if err == nil && n > 0 {
			switch s[len(s)-1] {
			case 'h':
				return now.Add(time.Duration(n) * time.Hour), nil
			case 'd':
				return now.AddDate(0, 0, n), nil
			case 'w':
				return now.AddDate(0, 0, 7*n), nil
			}
		}
	}
	return time.Time{}, errors.New(`use e.g. 12h, 7d, 2w, a date like 2027-01-31, or "never"`)
}

func (s *Store) CreateSession(hash string, expires time.Time) error {
	if _, err := s.db.Exec(`DELETE FROM sessions WHERE expires_at < ?`, time.Now().Unix()); err != nil {
		return err
	}
	_, err := s.db.Exec(`INSERT INTO sessions (hash, expires_at) VALUES (?, ?)`, hash, expires.Unix())
	return err
}

func (s *Store) SessionValid(hash string, now time.Time) (bool, error) {
	var exp int64
	err := s.db.QueryRow(`SELECT expires_at FROM sessions WHERE hash = ?`, hash).Scan(&exp)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && now.Unix() < exp, err
}

func (s *Store) DeleteSession(hash string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE hash = ?`, hash)
	return err
}

// DeleteAllSessions logs every browser out (used when the password changes).
func (s *Store) DeleteAllSessions() error {
	_, err := s.db.Exec(`DELETE FROM sessions`)
	return err
}

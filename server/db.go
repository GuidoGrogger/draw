// SQLite-Datenbank für Draw & Guess (modernc.org/sqlite, reines Go):
//   - sessions:  jede gestartete Spielsession (Solo & Multiplayer)
//   - api_calls: jeder KI-Check mit Kosten (USD) → Kostenkontrolle & Admin-Diagramm
//   - wins:      gewonnene Runden (Bild, Begriff, Zeit) → Social-Feed
//   - rounds:    Wort-Statistik (Erfolgsquote, Ratedauer)
//   - settings:  Monatslimit (EUR) u.a., änderbar über das Admin-Backend
//
// Schema und Datei sind dieselben wie zur Node-Fassung (better-sqlite3) —
// die bestehende Datenbank läuft ohne Umzug weiter.
package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS sessions (
  id         TEXT PRIMARY KEY,
  mode       TEXT NOT NULL,
  nickname   TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS api_calls (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id  TEXT,
  model       TEXT,
  cost_usd    REAL NOT NULL DEFAULT 0,
  duration_ms INTEGER,
  created_at  TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS wins (
  id         TEXT PRIMARY KEY,
  session_id TEXT,
  nickname   TEXT NOT NULL,
  mode       TEXT NOT NULL,
  word       TEXT NOT NULL,
  image      TEXT,
  strokes    TEXT,
  duration_s INTEGER,
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS settings (
  k TEXT PRIMARY KEY,
  v TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS rounds (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id TEXT,
  mode       TEXT NOT NULL,
  word       TEXT NOT NULL,
  success    INTEGER NOT NULL DEFAULT 0,
  duration_s INTEGER,
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX IF NOT EXISTS idx_api_calls_created ON api_calls(created_at);
CREATE INDEX IF NOT EXISTS idx_api_calls_session ON api_calls(session_id);
CREATE INDEX IF NOT EXISTS idx_wins_created ON wins(created_at);
CREATE INDEX IF NOT EXISTS idx_rounds_word ON rounds(word);
`

var settingDefaults = map[string]string{
	"monthly_limit_eur": "20", // Startwert: 20 € pro Monat
	"eur_per_usd":       "0.90",
}

type DB struct {
	db *sql.DB
	mu sync.Mutex // Monats-Cache
	mc struct {
		month string
		usd   float64
	}
}

func openDB(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // ein Schreiber, wie better-sqlite3
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	return &DB{db: db}, nil
}

func (d *DB) Close() error { return d.db.Close() }

// ---- Settings ----

func (d *DB) getSetting(k string) string {
	var v string
	if d.db.QueryRow("SELECT v FROM settings WHERE k = ?", k).Scan(&v) == nil {
		return v
	}
	return settingDefaults[k]
}

func (d *DB) setSetting(k string, v float64) {
	d.db.Exec("INSERT INTO settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v", k, jsNum(v))
}

// jsNum schreibt eine Zahl so, wie JavaScripts String(n) es täte.
func jsNum(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func (d *DB) monthlyLimitEur() float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(d.getSetting("monthly_limit_eur")), 64)
	if err != nil || v < 0 || math.IsInf(v, 0) {
		return 20
	}
	return v
}

func (d *DB) eurPerUsd() float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(d.getSetting("eur_per_usd")), 64)
	if err != nil || v <= 0 || math.IsInf(v, 0) {
		return 0.9
	}
	return v
}

// ---- Nicknames ----

var (
	anonAdj    = []string{"Flink", "Mutig", "Schlau", "Frech", "Leise", "Wild", "Bunt", "Tapfer", "Neugierig", "Verträumt", "Heimlich", "Sportlich"}
	anonAnimal = []string{"Fuchs", "Igel", "Eule", "Dachs", "Otter", "Luchs", "Biber", "Falke", "Marder", "Wiesel", "Kauz", "Hummel"}
	nickBadRe  = regexp.MustCompile("[\x00-\x1f\x7f<>]")
)

func anonymousNickname() string {
	return fmt.Sprintf("%ser %s %d", anonAdj[rand.IntN(len(anonAdj))], anonAnimal[rand.IntN(len(anonAnimal))], rand.IntN(90)+10)
}

// normalizeNickname säubert; leer → anonymer Name (im UI steht, dass Name
// und Siege öffentlich angezeigt werden können).
func normalizeNickname(raw any) string {
	s, _ := raw.(string)
	s = strings.TrimSpace(nickBadRe.ReplaceAllString(s, ""))
	s = cutUTF16(s, 24)
	if s == "" {
		return anonymousNickname()
	}
	return s
}

// cutUTF16 kürzt wie JavaScripts slice(0, n) — auf UTF-16-Einheiten, aber
// ohne ein Ersatzpaar zu zerreißen.
func cutUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}

// ---- Sessions ----

func (d *DB) createSession(mode string, rawNick any) (string, string) {
	id := uuid.NewString()
	nick := normalizeNickname(rawNick)
	d.db.Exec("INSERT INTO sessions (id, mode, nickname) VALUES (?, ?, ?)", id, mode, nick)
	return id, nick
}

func (d *DB) sessionExists(id any) bool {
	s, _ := id.(string)
	if s == "" {
		return false
	}
	var one int
	return d.db.QueryRow("SELECT 1 FROM sessions WHERE id = ?", s).Scan(&one) == nil
}

// ---- Kosten je KI-Check ----

func currentMonth() string { return time.Now().UTC().Format("2006-01") }

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (d *DB) recordAPICall(sessionID, model string, costUSD float64, durationMs int64) {
	if !(costUSD > 0) || math.IsInf(costUSD, 0) {
		costUSD = 0
	}
	d.db.Exec("INSERT INTO api_calls (session_id, model, cost_usd, duration_ms) VALUES (?, ?, ?, ?)", nullStr(sessionID), nullStr(model), costUSD, durationMs)
	d.mu.Lock()
	if d.mc.month == currentMonth() {
		d.mc.usd += costUSD
	} else {
		d.mc.month = ""
	}
	d.mu.Unlock()
}

func (d *DB) monthCostUSD() float64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if m := currentMonth(); d.mc.month != m {
		var t float64
		d.db.QueryRow(`SELECT COALESCE(SUM(cost_usd), 0) FROM api_calls
		  WHERE strftime('%Y-%m', created_at) = strftime('%Y-%m', 'now')`).Scan(&t)
		d.mc.month, d.mc.usd = m, t
	}
	return d.mc.usd
}

func (d *DB) monthCostEur() float64 { return d.monthCostUSD() * d.eurPerUsd() }

func (d *DB) limitReached() bool { return d.monthCostEur() >= d.monthlyLimitEur() }

// ---- Wins (Social-Feed) ----

var winImageRe = regexp.MustCompile(`^data:image/(png|jpeg);base64,[A-Za-z0-9+/=]+$`)

const winImageMax = 200000

// recordWin; durationS < 0 heißt „unbekannt" (NULL).
func (d *DB) recordWin(sessionID string, nick any, mode, word, image string, durationS float64) string {
	id := uuid.NewString()
	var img any
	if image != "" && len(image) <= winImageMax && winImageRe.MatchString(image) {
		img = image
	}
	var dur any
	if durationS >= 0 && !math.IsNaN(durationS) && !math.IsInf(durationS, 0) {
		dur = roundJS(durationS)
	}
	d.db.Exec(`INSERT INTO wins (id, session_id, nickname, mode, word, image, duration_s) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, nullStr(sessionID), normalizeNickname(nick), mode, cutUTF16(word, 60), img, dur)
	return id
}

func (d *DB) attachWinStrokes(winID string, strokes []Stroke) bool {
	b, _ := json.Marshal(strokes)
	if len(b) > 300000 {
		return false
	}
	r, err := d.db.Exec("UPDATE wins SET strokes = ? WHERE id = ?", string(b), winID)
	if err != nil {
		return false
	}
	n, _ := r.RowsAffected()
	return n > 0
}

type FeedEntry struct {
	ID        string          `json:"id"`
	Nickname  string          `json:"nickname"`
	Mode      string          `json:"mode"`
	Word      string          `json:"word"`
	Image     *string         `json:"image"`
	Strokes   json.RawMessage `json:"strokes"`
	DurationS *int64          `json:"durationS"`
	CreatedAt string          `json:"createdAt"`
}

func (d *DB) feed(limit int) []FeedEntry {
	limit = min(max(1, limit), 30)
	rows, err := d.db.Query(`SELECT id, nickname, mode, word, image, strokes, duration_s, created_at
	  FROM wins ORDER BY created_at DESC, rowid DESC LIMIT ?`, limit)
	out := []FeedEntry{}
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var e FeedEntry
		var img, str sql.NullString
		var dur sql.NullInt64
		if rows.Scan(&e.ID, &e.Nickname, &e.Mode, &e.Word, &img, &str, &dur, &e.CreatedAt) != nil {
			continue
		}
		if img.Valid {
			e.Image = &img.String
		}
		e.Strokes = json.RawMessage("null")
		if str.Valid && json.Valid([]byte(str.String)) {
			e.Strokes = json.RawMessage(str.String)
		}
		if dur.Valid {
			e.DurationS = &dur.Int64
		}
		e.CreatedAt += "Z" // SQLite speichert UTC ohne Zeitzonen-Suffix
		out = append(out, e)
	}
	return out
}

// ---- Runden (Wort-Statistik) ----

func (d *DB) recordRound(sessionID, mode, word string, success bool, durationS float64) {
	var dur any
	s := 0
	if success {
		s = 1
		if durationS >= 0 && !math.IsNaN(durationS) && !math.IsInf(durationS, 0) {
			dur = roundJS(durationS)
		}
	}
	d.db.Exec("INSERT INTO rounds (session_id, mode, word, success, duration_s) VALUES (?, ?, ?, ?, ?)",
		nullStr(sessionID), mode, cutUTF16(word, 60), s, dur)
}

// ---- Admin ----

type R = map[string]any

func (d *DB) query(q string, args ...any) []R {
	rows, err := d.db.Query(q, args...)
	out := []R{}
	if err != nil {
		return out
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if rows.Scan(ptrs...) != nil {
			continue
		}
		m := R{}
		for i, c := range cols {
			m[c] = vals[i]
		}
		out = append(out, m)
	}
	return out
}

func f64(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	}
	return 0
}

func (d *DB) wordStats() []R {
	out := []R{}
	for _, w := range d.query(`SELECT word, COUNT(*) AS rounds, SUM(success) AS hits,
	    AVG(CASE WHEN success = 1 THEN duration_s END) AS avg_s,
	    MIN(CASE WHEN success = 1 THEN duration_s END) AS best_s
	  FROM rounds GROUP BY word ORDER BY rounds DESC, word LIMIT 200`) {
		rounds, hits := f64(w["rounds"]), f64(w["hits"])
		rate := 0.0
		if rounds > 0 {
			rate = hits / rounds
		}
		var avg any
		if w["avg_s"] != nil {
			avg = roundJS(f64(w["avg_s"]))
		}
		out = append(out, R{"word": w["word"], "rounds": w["rounds"], "hits": w["hits"], "rate": rate, "avgS": avg, "bestS": w["best_s"]})
	}
	return out
}

func (d *DB) adminOverview() R {
	eur := d.eurPerUsd()
	days := []R{}
	for _, r := range d.query(`SELECT date(created_at) AS day, SUM(cost_usd) AS cost_usd, COUNT(*) AS calls
	  FROM api_calls WHERE created_at >= date('now', '-29 days') GROUP BY day ORDER BY day`) {
		days = append(days, R{"day": r["day"], "costUsd": f64(r["cost_usd"]), "costEur": f64(r["cost_usd"]) * eur, "calls": r["calls"]})
	}
	months := []R{}
	for _, r := range d.query(`SELECT strftime('%Y-%m', created_at) AS month, SUM(cost_usd) AS cost_usd, COUNT(*) AS calls
	  FROM api_calls GROUP BY month ORDER BY month DESC LIMIT 12`) {
		months = append(months, R{"month": r["month"], "costUsd": f64(r["cost_usd"]), "costEur": f64(r["cost_usd"]) * eur, "calls": r["calls"]})
	}
	sessions := []R{}
	for _, s := range d.query(`SELECT s.id, s.mode, s.nickname, s.created_at,
	    COALESCE(c.cost_usd, 0) AS cost_usd, COALESCE(c.calls, 0) AS calls, COALESCE(w.wins, 0) AS wins
	  FROM sessions s
	  LEFT JOIN (SELECT session_id, SUM(cost_usd) AS cost_usd, COUNT(*) AS calls FROM api_calls GROUP BY session_id) c ON c.session_id = s.id
	  LEFT JOIN (SELECT session_id, COUNT(*) AS wins FROM wins GROUP BY session_id) w ON w.session_id = s.id
	  ORDER BY s.created_at DESC LIMIT 25`) {
		sessions = append(sessions, R{"id": s["id"], "mode": s["mode"], "nickname": s["nickname"],
			"createdAt": fmt.Sprint(s["created_at"]) + "Z", "costUsd": f64(s["cost_usd"]), "calls": s["calls"], "wins": s["wins"]})
	}
	totals := R{"cost_usd": 0.0, "calls": 0}
	if t := d.query("SELECT COALESCE(SUM(cost_usd), 0) AS cost_usd, COUNT(*) AS calls FROM api_calls"); len(t) == 1 {
		totals = R{"cost_usd": f64(t[0]["cost_usd"]), "calls": t[0]["calls"]}
	}
	return R{
		"limitEur": d.monthlyLimitEur(), "eurPerUsd": eur,
		"monthCostUsd": d.monthCostUSD(), "monthCostEur": d.monthCostEur(),
		"days": days, "months": months, "sessions": sessions, "totals": totals, "words": d.wordStats(),
	}
}

// ---- Monitoring (nur Zahlen, keine Inhalte) ----

var monitoringQueries = [][2]string{
	{"sessions", "SELECT COUNT(*), COALESCE(SUM(created_at >= ?), 0) FROM sessions"},
	{"rounds", "SELECT COUNT(*), COALESCE(SUM(created_at >= ?), 0) FROM rounds"},
	{"rounds_solved", "SELECT COALESCE(SUM(success = 1), 0), COALESCE(SUM(success = 1 AND created_at >= ?), 0) FROM rounds"},
	{"wins", "SELECT COUNT(*), COALESCE(SUM(created_at >= ?), 0) FROM wins"},
	{"api_calls", "SELECT COUNT(*), COALESCE(SUM(created_at >= ?), 0) FROM api_calls"},
	{"api_cost_usd", "SELECT COALESCE(SUM(cost_usd), 0), COALESCE(SUM(CASE WHEN created_at >= ? THEN cost_usd ELSE 0 END), 0) FROM api_calls"},
}

type counter struct {
	Total float64  `json:"total"`
	New   *float64 `json:"new,omitempty"`
}

// monitoringSummary; sinceSQL ist UTC-Text im SQLite-Format 'YYYY-MM-DD HH:MM:SS'.
func (d *DB) monitoringSummary(sinceSQL string) map[string]counter {
	c := map[string]counter{}
	for _, q := range monitoringQueries {
		var t, n float64
		d.db.QueryRow(q[1], sinceSQL).Scan(&t, &n)
		c[q[0]] = counter{t, &n}
	}
	c["month_cost_eur"] = counter{Total: d.monthCostEur()}
	return c
}

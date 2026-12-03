// Draw & Guess Backend (Go) — die App ist offen (Verteilung nur per Link an
// Freunde); der Kostenschutz liegt im Monatslimit + Rate-Limiting.
//
//	POST /api/session/start : Spielsession anlegen (Nickname → DB)
//	POST /api/guess         : Canvas-Bild an Claude → Guesses + Fraud-Check (+ Kosten in DB)
//	POST /api/round/timeout : Solo-Runde abgelaufen (Wort-Statistik)
//	POST /api/win/strokes   : Strokes einer Siegerzeichnung nachreichen (animierter Feed)
//	GET  /api/feed          : öffentliche Liste gewonnener Runden (Startseite)
//	GET  /api/monitoring/summary : nur Zahlen, eigener Token (monitoring.go)
//	*    /api/admin/*       : geschütztes Admin-Backend (Kosten, Limit)
//	GET  /api/health
//	GET  /*                 : statisches Frontend (../web)
//	WS   /ws                : Multiplayer-Relay (Lobby, Live-Strokes)
//
// `draw-guess healthz` ist die Lebendprobe des Containers (kein curl im Abbild).
package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

const (
	minGuessInterval   = 4 * time.Second
	minSessionInterval = 2 * time.Second
	adminMaxFailures   = 10
	adminLock          = 15 * time.Minute
	bodyLimit          = 2.5 * 1024 * 1024
)

type strokeToken struct {
	winID   string
	expires time.Time
}

type failure struct {
	count int
	until time.Time
}

type Server struct {
	db        *DB
	hub       *Hub
	g         *Guesser
	adminCode string
	monToken  string
	webDir    string
	known     map[string]bool

	mu          sync.Mutex
	lastGuess   map[string]time.Time
	lastSession map[string]time.Time
	tokens      map[string]strokeToken
	adminFails  map[string]*failure
	monFails    map[string]*failure
	now         func() time.Time
}

func newServer(db *DB, words []string, g *Guesser, webDir string) *Server {
	known := map[string]bool{}
	for _, w := range words {
		known[w] = true
	}
	return &Server{db: db, hub: newHub(db, words), g: g, webDir: webDir, known: known,
		adminCode: os.Getenv("ADMIN_CODE"), monToken: os.Getenv("MONITORING_TOKEN"),
		lastGuess: map[string]time.Time{}, lastSession: map[string]time.Time{},
		tokens: map[string]strokeToken{}, adminFails: map[string]*failure{}, monFails: map[string]*failure{},
		now: time.Now}
}

// sweep: ein gemeinsamer Aufräum-Tick für alle Merk-Tabellen.
func (s *Server) sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	cut := now.Add(-10 * time.Minute)
	for k, t := range s.lastGuess {
		if t.Before(cut) {
			delete(s.lastGuess, k)
		}
	}
	for k, t := range s.lastSession {
		if t.Before(cut) {
			delete(s.lastSession, k)
		}
	}
	for k, v := range s.tokens {
		if v.expires.Before(now) {
			delete(s.tokens, k)
		}
	}
	for _, m := range []map[string]*failure{s.adminFails, s.monFails} {
		for k, f := range m {
			if f.until.Before(now) {
				delete(m, k)
			}
		}
	}
}

// clientIP: hinter nginx ist die Gegenstelle immer 127.0.0.1. nginx hängt
// die echte Client-IP als LETZTEN Eintrag an X-Forwarded-For an — vom Client
// mitgeschickte (fälschbare) Einträge stehen davor und zählen nicht.
func clientIP(r *http.Request) string {
	xff := r.Header.Get("X-Forwarded-For")
	if i := strings.LastIndex(xff, ","); i >= 0 {
		xff = xff[i+1:]
	}
	if ip := strings.TrimSpace(xff); ip != "" {
		return ip
	}
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i >= 0 {
		host = host[:i]
	}
	if host == "" {
		return "unknown"
	}
	return strings.Trim(host, "[]")
}

func cors(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type, X-Admin-Code")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	cors(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	b, _ := json.Marshal(v)
	w.Write(b)
}

// safeEqual: timing-sicher über Hashes, damit auch die Länge nichts verrät.
func safeEqual(a, b string) bool {
	ha, hb := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// readJSON liest ein JSON-Objekt; alles andere (auch zu groß) ist nil.
func readJSON(r *http.Request) map[string]any {
	b, err := io.ReadAll(io.LimitReader(r.Body, bodyLimit+1))
	if err != nil || len(b) > bodyLimit {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m
}

func str(v any) string { s, _ := v.(string); return s }

// jsNumber: JavaScripts Number(x) für die Felder, die hier vorkommen.
func jsNumber(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		t := strings.TrimSpace(x)
		if t == "" {
			return 0
		}
		f, err := strconv.ParseFloat(t, 64)
		if err != nil {
			return math.NaN()
		}
		return f
	case bool:
		if x {
			return 1
		}
		return 0
	case nil:
		return math.NaN() // undefined
	}
	return math.NaN()
}

// parseFloatJS: JavaScripts parseFloat — führende Zahl, Rest egal.
var leadNum = regexp.MustCompile(`^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?`)

func parseFloatJS(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		m := leadNum.FindString(strings.TrimSpace(x))
		if m == "" {
			return math.NaN()
		}
		f, _ := strconv.ParseFloat(m, 64)
		return f
	}
	return math.NaN()
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

func (s *Server) issueStrokeToken(winID string) string {
	t := uuid.NewString()
	s.mu.Lock()
	s.tokens[t] = strokeToken{winID, s.now().Add(5 * time.Minute)}
	s.mu.Unlock()
	return t
}

// rateOK: true und vermerkt, wenn seit dem letzten Mal genug Zeit verging.
func (s *Server) rateOK(m map[string]time.Time, key string, gap time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if t, ok := m[key]; ok && now.Sub(t) < gap {
		return false
	}
	m[key] = now
	return true
}

var imageRe = regexp.MustCompile(`^data:image/(png|jpeg);base64,`)

func (s *Server) handleGuess(w http.ResponseWriter, r *http.Request) {
	body := readJSON(r)
	if body == nil {
		writeJSON(w, 400, R{"error": "bad json"})
		return
	}
	image, ok := body["image"].(string)
	if !ok || !imageRe.MatchString(image) {
		writeJSON(w, 400, R{"error": "bad image"})
		return
	}
	exclude := sanitizeExcludeTerms(body["excludeTerms"])
	roomCode, playerID := str(body["roomCode"]), str(body["playerId"])
	viaRoom := roomCode != "" && playerID != "" && s.hub.roomHasPlayer(roomCode, playerID)
	solo := ""
	if !viaRoom && s.db.sessionExists(body["sessionId"]) {
		solo = str(body["sessionId"])
	}
	key := "c:" + clientIP(r)
	if viaRoom {
		key = "p:" + playerID
	} else if solo != "" {
		key = "s:" + solo
	}
	if !s.rateOK(s.lastGuess, key, minGuessInterval) {
		writeJSON(w, 429, R{"error": "rate"})
		return
	}
	if s.db.limitReached() {
		writeJSON(w, 503, R{"error": "limit", "message": fmt.Sprintf("Das Monatslimit von %.2f € ist erreicht. Nächsten Monat geht's weiter!", s.db.monthlyLimitEur())})
		return
	}
	roomSession, roomWord := s.hub.roomSessionAndWord(body["roomCode"])
	hint := str(body["targetWord"])
	if hint == "" {
		hint = roomWord
	}
	ai, err := s.g.Guess(r.Context(), image, exclude, hint)
	if err != nil {
		if errors.Is(err, errBusy) {
			writeJSON(w, 429, R{"error": "busy"})
			return
		}
		log.Printf("guess failed: %v", err)
		writeJSON(w, 502, R{"error": "KI-Anfrage fehlgeschlagen"})
		return
	}
	// Exakt gleiche (schon falsch geratene) Begriffe hart rausfiltern — der
	// Prompt allein hält das Modell nicht zuverlässig davon ab.
	ai.Guesses = filterRepeats(ai.Guesses, exclude)
	sessionID := solo
	if viaRoom {
		sessionID = roomSession
	}
	s.db.recordAPICall(sessionID, ai.Model, ai.CostUSD, ai.DurationMs)

	if viaRoom {
		res, winID := s.hub.duelGuess(roomCode, playerID, ai, image)
		if res["error"] != nil {
			writeJSON(w, 400, R{"error": res["error"]})
			return
		}
		if winID != "" {
			res["strokeToken"] = s.issueStrokeToken(winID)
		}
		writeJSON(w, 200, res)
		return
	}
	target := str(body["targetWord"])
	hit := !ai.WrittenText && target != "" && anyMatch(ai.Guesses, target)
	res := R{"guesses": ai.Guesses, "comment": ai.Comment, "hit": hit, "disqualified": ai.WrittenText}
	if ai.WrittenText {
		res["guesses"], res["comment"] = []Guess{}, ""
	}
	// Treffer in den Feed — nur echte Begriffe aus der Wortliste; targetWord
	// kommt vom Client und landete sonst als beliebiger Text im Feed.
	if hit && sessionID != "" && s.known[target] {
		el := jsNumber(body["elapsedS"])
		if !finite(el) {
			el = -1
		}
		winID := s.db.recordWin(sessionID, body["nickname"], "solo", target, image, el)
		res["strokeToken"] = s.issueStrokeToken(winID)
		s.db.recordRound(sessionID, "solo", target, true, el)
	}
	writeJSON(w, 200, res)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if e := recover(); e != nil {
			log.Printf("request error: %v", e)
			writeJSON(w, 500, R{"error": "internal"})
		}
	}()
	u := r.URL.RequestURI() // wie req.url in Node: Pfad + Query
	switch {
	case r.Method == "OPTIONS":
		cors(w)
		w.WriteHeader(204)
	case r.URL.Path == "/ws":
		s.serveWS(w, r)
	case r.Method == "POST" && u == "/api/session/start":
		if !s.rateOK(s.lastSession, clientIP(r), minSessionInterval) {
			writeJSON(w, 429, R{"error": "rate"})
			return
		}
		body := readJSON(r)
		if body == nil {
			body = R{}
		}
		id, nick := s.db.createSession("solo", body["nickname"])
		writeJSON(w, 200, R{"sessionId": id, "nickname": nick})
	case r.Method == "POST" && u == "/api/guess":
		s.handleGuess(w, r)
	case r.Method == "POST" && u == "/api/round/timeout":
		body := readJSON(r)
		if body == nil {
			body = R{}
		}
		word := str(body["word"])
		if !s.db.sessionExists(body["sessionId"]) || !s.known[word] {
			writeJSON(w, 400, R{"error": "bad request"})
			return
		}
		s.db.recordRound(str(body["sessionId"]), "solo", word, false, -1)
		writeJSON(w, 200, R{"ok": true})
	case r.Method == "POST" && u == "/api/win/strokes":
		body := readJSON(r)
		tok := str(body["token"])
		if body == nil || tok == "" {
			writeJSON(w, 400, R{"error": "bad request"})
			return
		}
		st := sanitizeStrokes(body["strokes"])
		if st == nil {
			writeJSON(w, 400, R{"error": "bad request"})
			return
		}
		s.mu.Lock()
		e, ok := s.tokens[tok]
		valid := ok && !e.expires.Before(s.now())
		if valid {
			delete(s.tokens, tok)
		}
		s.mu.Unlock()
		if !valid {
			writeJSON(w, 403, R{"error": "invalid token"})
			return
		}
		okw := s.db.attachWinStrokes(e.winID, st)
		writeJSON(w, map[bool]int{true: 200, false: 400}[okw], R{"ok": okw})
	case r.Method == "GET" && strings.HasPrefix(u, "/api/feed"):
		writeJSON(w, 200, R{"wins": s.db.feed(12)})
	case r.URL.Path == "/api/monitoring/summary":
		s.handleMonitoring(w, r)
	case strings.HasPrefix(u, "/api/admin/"):
		s.handleAdmin(w, r, u)
	case r.Method == "GET" && u == "/api/health":
		writeJSON(w, 200, R{"ok": true})
	case r.Method == "GET":
		s.serveStatic(w, r)
	default:
		writeJSON(w, 405, R{"error": "method not allowed"})
	}
}

func (s *Server) locked(m map[string]*failure, ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := m[ip]
	return f != nil && f.count >= adminMaxFailures && s.now().Before(f.until)
}

func (s *Server) fail(m map[string]*failure, ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := m[ip]
	if f == nil {
		f = &failure{}
		m[ip] = f
	}
	f.count++
	f.until = s.now().Add(adminLock)
}

func (s *Server) clearFail(m map[string]*failure, ip string) {
	s.mu.Lock()
	delete(m, ip)
	s.mu.Unlock()
}

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request, u string) {
	if s.adminCode == "" {
		writeJSON(w, 503, R{"error": "Admin-Backend nicht konfiguriert (ADMIN_CODE fehlt)"})
		return
	}
	ip := clientIP(r)
	if s.locked(s.adminFails, ip) {
		writeJSON(w, 429, R{"error": "Zu viele Fehlversuche — später erneut probieren."})
		return
	}
	if !safeEqual(r.Header.Get("X-Admin-Code"), s.adminCode) {
		s.fail(s.adminFails, ip)
		writeJSON(w, 401, R{"error": "unauthorized"})
		return
	}
	s.clearFail(s.adminFails, ip)
	switch {
	case r.Method == "POST" && u == "/api/admin/verify":
		writeJSON(w, 200, R{"ok": true})
	case r.Method == "GET" && u == "/api/admin/overview":
		writeJSON(w, 200, s.db.adminOverview())
	case r.Method == "POST" && u == "/api/admin/settings":
		body := readJSON(r)
		if body == nil {
			body = R{}
		}
		if l := parseFloatJS(body["monthlyLimitEur"]); finite(l) && l >= 0 && l <= 10000 {
			s.db.setSetting("monthly_limit_eur", l)
		}
		if k := parseFloatJS(body["eurPerUsd"]); finite(k) && k > 0 && k <= 10 {
			s.db.setSetting("eur_per_usd", k)
		}
		writeJSON(w, 200, R{"ok": true, "limitEur": s.db.monthlyLimitEur(), "eurPerUsd": s.db.eurPerUsd(), "monthCostEur": s.db.monthCostEur()})
	default:
		writeJSON(w, 404, R{"error": "not found"})
	}
}

// handleMonitoring: GET /api/monitoring/summary?since=<ISO-8601>, Bearer aus
// MONITORING_TOKEN (leer → Route existiert nicht). Liefert nur Zahlen.
func (s *Server) handleMonitoring(w http.ResponseWriter, r *http.Request) {
	send := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
	if s.monToken == "" {
		send(404, R{"error": "not found"})
		return
	}
	if r.Method != "GET" {
		send(405, R{"error": "method not allowed"})
		return
	}
	ip := clientIP(r)
	if s.locked(s.monFails, ip) {
		send(429, R{"error": "too many failures"})
		return
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" || !safeEqual(tok, s.monToken) {
		s.fail(s.monFails, ip)
		send(401, R{"error": "unauthorized"})
		return
	}
	s.clearFail(s.monFails, ip)
	now := s.now().UTC()
	since := now.Add(-24 * time.Hour)
	if q := r.URL.Query(); q.Has("since") {
		t, err := parseISO(q.Get("since"))
		if err != nil || t.After(now) || t.Before(now.Add(-400*24*time.Hour)) {
			send(400, R{"error": "invalid since"})
			return
		}
		since = t.UTC()
	}
	iso := func(t time.Time) string { return t.Format("2006-01-02T15:04:05.000Z") }
	send(200, struct {
		App      string             `json:"app"`
		Since    string             `json:"since"`
		Until    string             `json:"until"`
		Counters map[string]counter `json:"counters"`
	}{"draw", iso(since), iso(now), s.db.monitoringSummary(since.Format("2006-01-02 15:04:05"))})
}

func parseISO(v string) (time.Time, error) {
	for _, l := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.Parse(l, v); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("invalid")
}

var mimes = map[string]string{
	".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8",
	".css": "text/css; charset=utf-8", ".svg": "image/svg+xml", ".png": "image/png", ".ico": "image/x-icon",
}

func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request) {
	p, err := url.PathUnescape(r.URL.EscapedPath())
	if err != nil || strings.ContainsRune(p, 0) {
		writeJSON(w, 400, R{"error": "bad path"})
		return
	}
	switch p {
	case "/":
		p = "/index.html"
	case "/admin":
		p = "/admin.html"
	}
	file := filepath.Join(s.webDir, filepath.FromSlash(p))
	// Prefix-Prüfung MIT Trenner — sonst wäre „…/webfoo" ebenfalls erlaubt.
	if file != s.webDir && !strings.HasPrefix(file, s.webDir+string(filepath.Separator)) {
		writeJSON(w, 403, R{"error": "forbidden"})
		return
	}
	b, err := os.ReadFile(file)
	if err != nil {
		writeJSON(w, 404, R{"error": "not found"})
		return
	}
	ct := mimes[filepath.Ext(file)]
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(200)
	w.Write(b)
}

// ---- WebSocket-Relay ----

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

const (
	wsMaxPayload = 600 * 1024 // der Strokes-Deckel liegt bei 300 kB
	heartbeat    = 30 * time.Second
)

func (s *Server) serveWS(w http.ResponseWriter, r *http.Request) {
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(wsMaxPayload)
	c := newConn(nil)
	// Schreiber: Nachrichten aus dem Puffer, dazu alle 30 s ein Ping. In der
	// Lobby fließt sonst nichts, und Proxys kappen leere Verbindungen nach
	// ~60 s. Ist der Puffer zu, geht die Verbindung zu.
	go func() {
		t := time.NewTicker(heartbeat)
		defer t.Stop()
		defer ws.Close()
		for {
			select {
			case b, ok := <-c.out:
				if !ok {
					ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
					return
				}
				ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
				if ws.WriteMessage(websocket.TextMessage, b) != nil {
					return
				}
			case <-t.C:
				if ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)) != nil {
					return
				}
			}
		}
	}()
	// Wer zwei Pings lang nicht antwortet, ist tot (wie terminate() in Node).
	alive := func() { ws.SetReadDeadline(time.Now().Add(2*heartbeat + 5*time.Second)) }
	alive()
	ws.SetPongHandler(func(string) error { alive(); return nil })
	defer s.hub.disconnect(c)
	for {
		_, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		alive()
		if len(data) > 500000 {
			data = data[:500000]
		}
		var msg map[string]any
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		s.hub.message(c, msg)
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthz" {
		port := envOr("PORT", "8790")
		cl := &http.Client{Timeout: 4 * time.Second}
		res, err := cl.Get("http://127.0.0.1:" + port + "/api/health")
		if err != nil || res.StatusCode != 200 {
			os.Exit(1)
		}
		return
	}
	webDir := envOr("WEB_DIR", "")
	if webDir == "" {
		exe, _ := os.Executable()
		webDir = filepath.Join(filepath.Dir(exe), "..", "web")
		if _, err := os.Stat(webDir); err != nil {
			webDir = "../web" // aus server/ gestartet (lokal)
		}
	}
	webDir, _ = filepath.Abs(webDir)
	words, err := loadWords(filepath.Join(webDir, "src", "words.js"))
	if err != nil {
		log.Fatal(err)
	}
	dbPath := envOr("DB_PATH", "data/draw-guess.sqlite")
	db, err := openDB(dbPath)
	if err != nil {
		log.Fatal(err)
	}
	g := newGuesser()
	s := newServer(db, words, g, webDir)
	if s.adminCode == "" {
		log.Print("WARNUNG: ADMIN_CODE ist nicht gesetzt — das Admin-Backend ist deaktiviert.")
	}
	if g.APIKey == "" && g.OAuth == "" && !g.Fake {
		log.Print("WARNUNG: Weder CLAUDE_CODE_OAUTH_TOKEN noch ANTHROPIC_API_KEY gesetzt — /api/guess wird fehlschlagen.")
	}
	go func() {
		for range time.Tick(time.Minute) {
			s.sweep()
			s.hub.sweepLobbies()
		}
	}()
	addr := envOr("BIND_ADDR", "127.0.0.1") + ":" + envOr("PORT", "8790")
	srv := &http.Server{Addr: addr, Handler: s, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("Draw & Guess Server läuft auf http://%s (%d Wörter)", addr, len(words))
	log.Printf("Datenbank: %s", dbPath)
	log.Fatal(srv.ListenAndServe())
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

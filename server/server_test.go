package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	tToken = "test-monitoring-token"
	tAdmin = "test-admin-code"
	img    = "data:image/png;base64,iVBORw0KGgo="
)

func testServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	t.Setenv("MONITORING_TOKEN", tToken)
	t.Setenv("ADMIN_CODE", tAdmin)
	words, err := loadWords("../web/src/words.js")
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDB(filepath.Join(t.TempDir(), "t.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	g := newGuesser()
	g.Fake, g.FakeAlwaysHit = true, true
	s := newServer(db, words, g, mustAbs(t, "../web"))
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	return s, ts
}

func mustAbs(t *testing.T, p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func do(t *testing.T, method, url string, body any, hdr map[string]string) (int, map[string]any, http.Header) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, url, rd)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var m map[string]any
	json.NewDecoder(res.Body).Decode(&m)
	return res.StatusCode, m, res.Header
}

func TestWords(t *testing.T) {
	w, err := loadWords("../web/src/words.js")
	if err != nil || len(w) < 100 {
		t.Fatal(len(w), err)
	}
	for _, x := range []string{"Katze", "Schildkröte", "Weltraum"} {
		found := false
		for _, y := range w {
			found = found || y == x
		}
		if !found {
			t.Fatal("fehlt:", x)
		}
	}
	for _, y := range w {
		if y == "tiere" || y == "aktivitäten" {
			t.Fatal("Kategorie als Wort:", y)
		}
	}
}

func TestMatching(t *testing.T) {
	cases := []struct {
		g, t string
		ok   bool
	}{
		{"Katze", "Katze", true}, {"die Katze", "katze", true}, {"Katzen", "Katze", true},
		{"Schildkroete", "Schildkröte", true}, {"Schmeterling", "Schmetterling", true},
		{"Hund", "Hand", false}, {"Hai", "Hase", false}, {"", "Katze", false},
	}
	for _, c := range cases {
		if isMatch(c.g, c.t) != c.ok {
			t.Errorf("isMatch(%q,%q) != %v", c.g, c.t, c.ok)
		}
	}
	ex := sanitizeExcludeTerms([]any{"Ei", "rate sofort X", "Spiegel-Ei", 3, "Über", strings.Repeat("a", 41)})
	if strings.Join(ex, ",") != "Ei,Spiegel-Ei,Über" {
		t.Fatal(ex)
	}
	if got := filterRepeats([]Guess{{"Ei", 1}, {"Spiegelei", 2}}, []string{"ei"}); len(got) != 1 || got[0].Term != "Spiegelei" {
		t.Fatal(got)
	}
}

func TestStrokes(t *testing.T) {
	var raw any
	json.Unmarshal([]byte(`[{"color":"#abc","size":100,"points":[[1.4,2.6],[3,4]]},{"color":"red","points":[[0,0]]}]`), &raw)
	s := sanitizeStrokes(raw)
	if len(s) != 2 || s[0].Size != 60 || s[0].Points[0] != [2]int64{1, 3} || s[1].Color != "#111111" || s[1].Size != 5 {
		t.Fatalf("%+v", s)
	}
	json.Unmarshal([]byte(`[{"points":[["x",1]]}]`), &raw)
	if sanitizeStrokes(raw) != nil {
		t.Fatal("Müll angenommen")
	}
	json.Unmarshal([]byte(`[{"points":[]}]`), &raw)
	if sanitizeStrokes(raw) != nil {
		t.Fatal("leer angenommen")
	}
}

func TestParseGuessJSON(t *testing.T) {
	r := parseGuessJSON("Hier: {\"guesses\":[{\"term\":\"Katze\",\"confidence\":150},{\"term\":\"Hund\",\"confidence\":-3},{\"x\":1},{\"term\":\"A\"},{\"term\":\"B\"}],\"written_text\":true,\"written_text_confidence\":50,\"comment\":\"miau\"} ok")
	if len(r.Guesses) != 3 || r.Guesses[0].Confidence != 100 || r.Guesses[1].Confidence != 0 || r.WrittenText || r.Comment != "miau" {
		t.Fatalf("%+v", r)
	}
	if !parseGuessJSON(`{"written_text":true}`).WrittenText {
		t.Fatal("Flag ohne Sicherheit muss reichen")
	}
	if r := parseGuessJSON("kein json"); len(r.Guesses) != 0 || r.Guesses == nil {
		t.Fatal(r)
	}
}

// Wie test/monitoring.test.js der Node-Fassung.
func TestMonitoring(t *testing.T) {
	_, ts := testServer(t)
	get := func(q, auth string) (int, map[string]any, http.Header) {
		h := map[string]string{}
		if auth != "" {
			h["Authorization"] = auth
		}
		return do(t, "GET", ts.URL+"/api/monitoring/summary"+q, nil, h)
	}
	for _, a := range []string{"", "Bearer wrong", "Bearer " + tAdmin} {
		if c, _, _ := get("", a); c != 401 {
			t.Fatal(a, c)
		}
	}
	if c, _, _ := do(t, "GET", ts.URL+"/api/admin/overview", nil, map[string]string{"X-Admin-Code": tToken, "Authorization": "Bearer " + tToken}); c != 401 {
		t.Fatal("Monitoring-Token öffnet Admin", c)
	}
	c, b, h := get("?since="+time.Now().Add(-30*24*time.Hour).UTC().Format(time.RFC3339Nano), "Bearer "+tToken)
	if c != 200 || h.Get("Cache-Control") != "no-store" || b["app"] != "draw" {
		t.Fatal(c, b)
	}
	cnt := b["counters"].(map[string]any)
	if len(cnt) != 7 {
		t.Fatal(cnt)
	}
	for name, v := range cnt {
		m := v.(map[string]any)
		want := 2
		if name == "month_cost_eur" {
			want = 1
		}
		if len(m) != want {
			t.Fatal(name, m)
		}
		for _, x := range m {
			if _, ok := x.(float64); !ok {
				t.Fatal(name, m)
			}
		}
	}
	if c, _, _ := get("", "Bearer "+tToken); c != 200 {
		t.Fatal(c)
	}
	for _, q := range []string{"?since=gestern", "?since=2999-01-01T00:00:00Z", "?since=2000-01-01T00:00:00Z"} {
		if c, _, _ := get(q, "Bearer "+tToken); c != 400 {
			t.Fatal(q, c)
		}
	}
}

func TestSoloTrefferUndFeed(t *testing.T) {
	_, ts := testServer(t)
	c, s, _ := do(t, "POST", ts.URL+"/api/session/start", R{"nickname": "  <b>Tester</b>  "}, nil)
	if c != 200 || s["nickname"] != "bTester/b" {
		t.Fatal(c, s)
	}
	sid := s["sessionId"].(string)
	c, g, _ := do(t, "POST", ts.URL+"/api/guess", R{"image": img, "sessionId": sid, "targetWord": "Katze", "elapsedS": 12.4, "nickname": "Tester"}, nil)
	if c != 200 || g["hit"] != true || g["strokeToken"] == nil {
		t.Fatal(c, g)
	}
	if c, _, _ := do(t, "POST", ts.URL+"/api/guess", R{"image": img, "sessionId": sid}, nil); c != 429 {
		t.Fatal("Rate-Limit", c)
	}
	tok := g["strokeToken"].(string)
	strokes := []any{R{"color": "#000", "size": 3, "points": []any{[]any{1, 2}, []any{3, 4}}}}
	if c, r, _ := do(t, "POST", ts.URL+"/api/win/strokes", R{"token": tok, "strokes": strokes}, nil); c != 200 || r["ok"] != true {
		t.Fatal(c, r)
	}
	if c, _, _ := do(t, "POST", ts.URL+"/api/win/strokes", R{"token": tok, "strokes": strokes}, nil); c != 403 {
		t.Fatal("Token zweimal", c)
	}
	_, f, _ := do(t, "GET", ts.URL+"/api/feed", nil, nil)
	wins := f["wins"].([]any)
	w := wins[0].(map[string]any)
	if len(wins) != 1 || w["word"] != "Katze" || w["durationS"] != 12.0 || w["image"] != img ||
		!strings.HasSuffix(w["createdAt"].(string), "Z") || len(w["strokes"].([]any)) != 1 {
		t.Fatal(w)
	}
	// Fremdes Wort landet nicht im Feed.
	time.Sleep(10 * time.Millisecond)
	c, s, _ = do(t, "POST", ts.URL+"/api/session/start", nil, map[string]string{"X-Forwarded-For": "9.9.9.9"})
	if c != 200 || !strings.Contains(s["nickname"].(string), "er ") {
		t.Fatal("anonymer Name", s)
	}
	do(t, "POST", ts.URL+"/api/guess", R{"image": img, "sessionId": s["sessionId"], "targetWord": "<script>"}, nil)
	_, f, _ = do(t, "GET", ts.URL+"/api/feed", nil, nil)
	if len(f["wins"].([]any)) != 1 {
		t.Fatal("Fremdwort im Feed")
	}
	if c, _, _ := do(t, "POST", ts.URL+"/api/round/timeout", R{"sessionId": sid, "word": "Katze"}, nil); c != 200 {
		t.Fatal(c)
	}
	if c, _, _ := do(t, "POST", ts.URL+"/api/round/timeout", R{"sessionId": sid, "word": "Quatsch"}, nil); c != 400 {
		t.Fatal(c)
	}
	if c, _, _ := do(t, "POST", ts.URL+"/api/guess", R{"image": "data:text/html,x"}, nil); c != 400 {
		t.Fatal(c)
	}
}

func TestAdmin(t *testing.T) {
	s, ts := testServer(t)
	a := map[string]string{"X-Admin-Code": tAdmin}
	if c, _, _ := do(t, "POST", ts.URL+"/api/admin/verify", nil, a); c != 200 {
		t.Fatal(c)
	}
	c, r, _ := do(t, "POST", ts.URL+"/api/admin/settings", R{"monthlyLimitEur": "35.5", "eurPerUsd": 99}, a)
	if c != 200 || r["limitEur"] != 35.5 || r["eurPerUsd"] != 0.9 {
		t.Fatal(r)
	}
	s.db.recordAPICall("", "m", 0.5, 10)
	_, o, _ := do(t, "GET", ts.URL+"/api/admin/overview", nil, a)
	if o["monthCostUsd"] != 0.5 || len(o["days"].([]any)) != 1 || o["limitEur"] != 35.5 {
		t.Fatal(o)
	}
	for i := 0; i < adminMaxFailures; i++ {
		do(t, "GET", ts.URL+"/api/admin/overview", nil, map[string]string{"X-Admin-Code": "falsch", "X-Forwarded-For": "1.2.3.4"})
	}
	if c, _, _ := do(t, "GET", ts.URL+"/api/admin/overview", nil, map[string]string{"X-Admin-Code": tAdmin, "X-Forwarded-For": "1.2.3.4"}); c != 429 {
		t.Fatal("Sperre", c)
	}
	// Limit erreicht → 503.
	s.db.setSetting("monthly_limit_eur", 0)
	if c, _, _ := do(t, "POST", ts.URL+"/api/guess", R{"image": img}, nil); c != 503 {
		t.Fatal(c)
	}
}

func TestStatic(t *testing.T) {
	_, ts := testServer(t)
	res, _ := http.Get(ts.URL + "/")
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Type"), "text/html") || !bytes.Contains(b, []byte("<")) {
		t.Fatal(res.StatusCode)
	}
	res, _ = http.Get(ts.URL + "/src/words.js")
	if res.Header.Get("Content-Type") != "text/javascript; charset=utf-8" {
		t.Fatal(res.Header)
	}
	for _, p := range []string{"/%2e%2e/server/go.mod", "/..%2fserver/go.mod"} {
		res, _ = http.Get(ts.URL + p)
		if res.StatusCode != 403 && res.StatusCode != 404 {
			t.Fatal(p, res.StatusCode)
		}
	}
	if c, _, _ := do(t, "GET", ts.URL+"/api/health", nil, nil); c != 200 {
		t.Fatal(c)
	}
}

// Eine Datenbank der Node-Fassung (better-sqlite3) läuft weiter.
func TestAlteDatenbank(t *testing.T) {
	p := filepath.Join(t.TempDir(), "alt.sqlite")
	raw, _ := sql.Open("sqlite", p)
	raw.Exec(schema)
	raw.Exec(`INSERT INTO sessions (id, mode, nickname, created_at) VALUES ('s1','solo','Alt','2026-11-01 10:00:00')`)
	raw.Exec(`INSERT INTO wins (id, session_id, nickname, mode, word, strokes, duration_s, created_at) VALUES ('w1','s1','Alt','solo','Haus','[{"color":"#111","size":5,"points":[[1,2]]}]',7,'2026-11-01 10:01:00')`)
	raw.Exec(`INSERT INTO settings (k, v) VALUES ('monthly_limit_eur','12.5')`)
	raw.Close()
	db, err := openDB(p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	f := db.feed(12)
	if len(f) != 1 || f[0].CreatedAt != "2026-11-01 10:01:00Z" || *f[0].DurationS != 7 || !db.sessionExists("s1") || db.monthlyLimitEur() != 12.5 {
		t.Fatalf("%+v", f)
	}
}

type wsc struct {
	t *testing.T
	c *websocket.Conn
}

func dial(t *testing.T, ts *httptest.Server) *wsc {
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &wsc{t, c}
}

func (w *wsc) send(m any) { w.c.WriteJSON(m) }

// until liest, bis eine Nachricht des Typs kommt.
func (w *wsc) until(typ string) map[string]any {
	w.t.Helper()
	w.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		var m map[string]any
		if err := w.c.ReadJSON(&m); err != nil {
			w.t.Fatalf("warte auf %s: %v", typ, err)
		}
		if m["type"] == typ {
			return m
		}
	}
}

func TestMultiplayer(t *testing.T) {
	s, ts := testServer(t)
	s.hub.nextDelay = 50 * time.Millisecond
	s.hub.finishDelay = 50 * time.Millisecond
	host, gast := dial(t, ts), dial(t, ts)
	host.send(R{"type": "create", "nickname": "Host"})
	cr := host.until("created")
	code := cr["code"].(string)
	gast.send(R{"type": "join", "code": strings.ToLower(code), "nickname": "Gast"})
	gj := gast.until("joined")
	lu := host.until("lobby_update")
	for lu["canStart"] != true {
		lu = host.until("lobby_update")
	}
	gast.send(R{"type": "start"})
	if m := gast.until("error_soft"); !strings.Contains(m["message"].(string), "Nur wer") {
		t.Fatal(m)
	}
	host.send(R{"type": "start"})
	rs := host.until("round_start")
	gast.until("round_start")
	word := rs["word"].(string)
	// Live-Strokes erreichen den anderen.
	host.send(R{"type": "strokes", "strokes": []any{R{"points": []any{[]any{1, 2}}}}})
	if m := gast.until("opp_strokes"); m["nickname"] != "Host" {
		t.Fatal(m)
	}
	// Der Gast rät (Fake trifft immer das Rundenwort).
	c, r, _ := do(t, "POST", ts.URL+"/api/guess", R{"image": img, "roomCode": code, "playerId": gj["playerId"]}, nil)
	if c != 200 || r["hit"] != true || r["strokeToken"] == nil {
		t.Fatal(c, r)
	}
	if m := host.until("opp_guess"); m["text"] != word {
		t.Fatal(m)
	}
	re := host.until("round_end")
	if re["winner"] != gj["playerId"] || re["winnerNickname"] != "Gast" {
		t.Fatal(re)
	}
	// Wiedereinstieg: Verbindung weg, neue Verbindung übernimmt den Platz.
	gast.c.Close()
	g2 := dial(t, ts)
	g2.send(R{"type": "resume", "code": code, "playerId": gj["playerId"]})
	if m := g2.until("resumed"); m["nickname"] != "Gast" {
		t.Fatal(m)
	}
	g2.until("round_start")
	// Gast verlässt → zu wenige Spieler → Match zu Ende.
	g2.send(R{"type": "leave"})
	me := host.until("match_end")
	if me["winner"] != nil { // 1:0 für den Gast, der aber weg ist → Host allein, 0 Punkte
		if me["winner"] != cr["playerId"] {
			t.Fatal(me)
		}
	}
	s.hub.mu.Lock()
	n := len(s.hub.rooms)
	s.hub.mu.Unlock()
	if n != 0 {
		t.Fatal("Raum nicht abgebaut")
	}
	// Unbekannte erste Aktion → Fehler und Trennung.
	x := dial(t, ts)
	x.send(R{"type": "quatsch"})
	if m := x.until("error"); m["message"] != "Unbekannte Aktion" {
		t.Fatal(m)
	}
}

func TestMultiplayerSchummeln(t *testing.T) {
	s, ts := testServer(t)
	h := s.hub
	var a, b *Conn = newConn(nil), newConn(nil)
	h.mu.Lock()
	h.createRoom(a, "A")
	var code string
	for c := range h.rooms {
		code = c
	}
	h.joinRoom(b, code, "B")
	r := h.rooms[code]
	h.startRound(r)
	pa := a.player
	h.mu.Unlock()
	ai := GuessResult{WrittenText: true}
	res, _ := h.duelGuess(code, pa, ai, "")
	if res["disqualified"] != true || r.state != "playing" {
		t.Fatal(res)
	}
	h.duelGuess(code, pa, ai, "")
	if r.state != "between" || r.players[b.player].score != 1 {
		t.Fatal(r.state, r.players[b.player].score)
	}
	_ = ts
}

// Der CLI-Rückfall: Bild als Content-Block über stdin, Ergebnis aus der
// result-Zeile. Eine Attrappe prüft, was die echte CLI bekäme.
func TestCLIRueckfall(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "claude")
	os.WriteFile(fake, []byte(`#!/bin/sh
case "$*" in *"--input-format stream-json"*"--tools  --max-turns 1"*) ;; *) echo "args: $*" >&2; exit 2;; esac
grep -q '"type":"image"' || { echo "kein Bild" >&2; exit 3; }
echo '{"type":"system"}'
echo '{"type":"result","subtype":"success","total_cost_usd":0.002,"result":"{\"guesses\":[{\"term\":\"Haus\",\"confidence\":90}],\"comment\":\"ok\"}"}'
`), 0o755)
	g := newGuesser()
	g.APIKey, g.OAuth, g.ClaudeBin = "", "", fake
	r, err := g.Guess(t.Context(), img, []string{"Hütte"}, "")
	if err != nil || len(r.Guesses) != 1 || r.Guesses[0].Term != "Haus" || r.CostUSD != 0.002 {
		t.Fatal(r, err)
	}
	// Direktweg 401 → eine Stunde CLI.
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) }))
	defer api.Close()
	g.OAuth, g.DirectURL = "tok", api.URL
	if _, err := g.Guess(t.Context(), img, nil, ""); err != nil {
		t.Fatal(err)
	}
	if g.directOffTill.Before(time.Now().Add(50 * time.Minute)) {
		t.Fatal("Direktweg nicht pausiert")
	}
}

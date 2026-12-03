// Multiplayer-Räume: Lobby mit Einladungslink, Host startet das Spiel, alle
// malen denselben Begriff, Live-Strokes an alle Mitspieler. Der Server ist
// die Autorität: er kennt das Rundenwort, wertet Treffer aus und entscheidet
// Runden-/Matchsieg. Wins landen in der Datenbank (Social-Feed).
//
// Nebenläufigkeit: EIN Schloss (Hub.mu) für alle Räume — wie die eine
// Ereignisschleife der Node-Fassung. Gesendet wird nie unter dem Schloss
// blockierend: jede Verbindung hat einen Puffer und einen eigenen Schreiber.
// Zeitgeber tragen eine Generation; ein überholter Zeitgeber tut nichts
// (das, was clearTimeout in Node garantierte).
package main

import (
	"cmp"
	"encoding/json"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	totalRounds     = 10
	roundSeconds    = 90
	nextRoundDelay  = 9 * time.Second
	maxPlayers      = 8
	minPlayers      = 2
	resumeGrace     = 15 * time.Minute // App-Wechsel am Handy: Platz bleibt frei
	codeChars       = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	lobbyMaxMinutes = 20
)

// Conn ist eine Spielerverbindung (WebSocket oder Test-Attrappe).
type Conn struct {
	out    chan []byte
	closed bool
	close  func() // Verbindung hart trennen
	room   *Room  // unter Hub.mu
	player string // unter Hub.mu
	joined bool
	joins  int
}

func newConn(close func()) *Conn { return &Conn{out: make(chan []byte, 256), close: close} }

// push reiht ein; ein voller Puffer heißt: der Client liest nicht mehr —
// dann wird getrennt statt gewartet.
func (c *Conn) push(msg any) {
	if c == nil || c.closed {
		return
	}
	b, _ := json.Marshal(msg)
	select {
	case c.out <- b:
	default:
		c.shut()
	}
}

func (c *Conn) shut() {
	if c.closed {
		return
	}
	c.closed = true
	close(c.out)
	if c.close != nil {
		c.close()
	}
}

type Player struct {
	conn      *Conn
	nickname  string
	score     int
	cheats    int
	connected bool
	removeGen int
}

type Room struct {
	code, hostID, sessionID string
	order                   []string // Einfügereihenfolge (Map in JS)
	players                 map[string]*Player
	state                   string // lobby | playing | between | done
	round                   int
	word                    string
	usedWords               []string
	roundStart              time.Time
	timerGen                int
	lobbyAge                int
}

type Hub struct {
	mu    sync.Mutex
	rooms map[string]*Room
	db    *DB
	words []string
	// Zeitverhalten (Tests drehen es herunter).
	roundLen, roundGrace, nextDelay, finishDelay, grace time.Duration
}

func newHub(db *DB, words []string) *Hub {
	return &Hub{rooms: map[string]*Room{}, db: db, words: words,
		roundLen: roundSeconds * time.Second, roundGrace: 4 * time.Second,
		nextDelay: nextRoundDelay, finishDelay: 5 * time.Second, grace: resumeGrace}
}

func (h *Hub) makeCode() string {
	for {
		b := make([]byte, 4)
		for i := range b {
			b[i] = codeChars[rand.IntN(len(codeChars))]
		}
		if _, ok := h.rooms[string(b)]; !ok {
			return string(b)
		}
	}
}

func (r *Room) broadcast(msg any) {
	for _, id := range r.order {
		r.players[id].conn.push(msg)
	}
}

func (r *Room) scores() map[string]int {
	s := map[string]int{}
	for id, p := range r.players {
		s[id] = p.score
	}
	return s
}

type playerInfo struct {
	ID        string `json:"id"`
	Nickname  string `json:"nickname"`
	IsHost    bool   `json:"isHost"`
	Score     int    `json:"score"`
	Connected bool   `json:"connected"`
}

func (r *Room) playerList() []playerInfo {
	out := []playerInfo{}
	for _, id := range r.order {
		p := r.players[id]
		out = append(out, playerInfo{id, p.nickname, id == r.hostID, p.score, p.connected})
	}
	return out
}

func (r *Room) lobbyUpdate() {
	r.broadcast(R{"type": "lobby_update", "players": r.playerList(), "canStart": len(r.players) >= minPlayers, "minPlayers": minPlayers})
}

func (h *Hub) getRoom(code any) *Room {
	s, _ := code.(string)
	return h.rooms[strings.ToUpper(s)]
}

// after setzt den Zeitgeber des Raums neu; ältere laufen ins Leere.
func (h *Hub) after(r *Room, d time.Duration, f func()) {
	r.timerGen++
	gen := r.timerGen
	time.AfterFunc(d, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if r.timerGen == gen {
			f()
		}
	})
}

func (h *Hub) createRoom(c *Conn, nick any) {
	code := h.makeCode()
	pid := uuid.NewString()
	sid, nickname := h.db.createSession("multi", nick)
	r := &Room{code: code, hostID: pid, sessionID: sid, state: "lobby",
		players: map[string]*Player{pid: {conn: c, nickname: nickname, connected: true}}, order: []string{pid}}
	h.rooms[code] = r
	c.room, c.player = r, pid
	c.push(R{"type": "created", "code": code, "playerId": pid, "nickname": nickname, "totalRounds": totalRounds})
	r.lobbyUpdate()
}

func (h *Hub) joinRoom(c *Conn, code, nick any) {
	r := h.getRoom(code)
	switch {
	case r == nil:
		c.push(R{"type": "error", "message": "Raum nicht gefunden – Link abgelaufen?"})
		return
	case r.state != "lobby":
		c.push(R{"type": "error", "message": "Das Spiel läuft schon."})
		return
	case len(r.players) >= maxPlayers:
		c.push(R{"type": "error", "message": "Raum ist voll."})
		return
	}
	pid := uuid.NewString()
	nickname := normalizeNickname(nick)
	r.players[pid] = &Player{conn: c, nickname: nickname, connected: true}
	r.order = append(r.order, pid)
	c.room, c.player = r, pid
	c.push(R{"type": "joined", "code": r.code, "playerId": pid, "nickname": nickname, "totalRounds": totalRounds})
	r.lobbyUpdate()
}

// resumeRoom: Wiedereinstieg nach Verbindungsabbruch — der neue Socket
// übernimmt den Platz, ein Zustands-Schnappschuss folgt.
func (h *Hub) resumeRoom(c *Conn, code, playerID any) bool {
	r := h.getRoom(code)
	pid, _ := playerID.(string)
	var p *Player
	if r != nil {
		p = r.players[pid]
	}
	if p == nil {
		c.push(R{"type": "error", "message": "Das Spiel ist leider schon vorbei."})
		return false
	}
	if p.conn != nil && p.conn != c {
		p.conn.room = nil
		p.conn.shut()
	}
	p.removeGen++
	p.connected, p.conn = true, c
	c.room, c.player = r, pid
	var word, remaining any
	if r.state == "playing" {
		word = r.word
		remaining = max(1, int((h.roundLen-time.Since(r.roundStart)+500*time.Millisecond)/time.Second))
	}
	c.push(R{"type": "resumed", "code": r.code, "playerId": pid, "nickname": p.nickname,
		"isHost": pid == r.hostID, "state": r.state, "round": r.round, "totalRounds": totalRounds,
		"word": word, "remaining": remaining, "players": r.playerList(), "canStart": len(r.players) >= minPlayers})
	if r.state == "lobby" {
		r.lobbyUpdate()
	}
	return true
}

func (h *Hub) startMatch(c *Conn) {
	r := c.room
	if r == nil || r.state != "lobby" {
		return
	}
	if c.player != r.hostID {
		c.push(R{"type": "error_soft", "message": "Nur wer die Session gestartet hat, kann das Spiel starten."})
		return
	}
	if len(r.players) < minPlayers {
		c.push(R{"type": "error_soft", "message": "Mindestens zwei Spieler nötig."})
		return
	}
	h.startRound(r)
}

func (h *Hub) startRound(r *Room) {
	if len(r.players) < minPlayers || r.state == "done" {
		return
	}
	r.round++
	r.word = pickWord(h.words, r.usedWords)
	r.usedWords = append(r.usedWords, r.word)
	r.state = "playing"
	r.roundStart = time.Now()
	for _, p := range r.players {
		p.cheats = 0
	}
	r.broadcast(R{"type": "round_start", "round": r.round, "totalRounds": totalRounds, "word": r.word,
		"duration": int(h.roundLen / time.Second), "players": r.playerList()})
	h.after(r, h.roundLen+h.roundGrace, func() { h.endRound(r, "", false, "") })
}

func (h *Hub) endRound(r *Room, winnerID string, cheated bool, winnerImage string) {
	if r.state != "playing" {
		return
	}
	r.state = "between"
	r.timerGen++
	winner := r.players[winnerID]
	if winner != nil {
		winner.score++
	}
	h.db.recordRound(r.sessionID, "multi", r.word, winner != nil, time.Since(r.roundStart).Seconds())
	var w, wn, wi any
	if winnerID != "" {
		w = winnerID
	}
	if winner != nil {
		wn = winner.nickname
	}
	if winnerImage != "" {
		wi = winnerImage
	}
	r.broadcast(R{"type": "round_end", "winner": w, "winnerNickname": wn, "winnerImage": wi,
		"word": r.word, "scores": r.scores(), "players": r.playerList(), "cheated": cheated})
	if r.round >= totalRounds {
		r.state = "done"
		h.after(r, h.finishDelay, func() { h.finishMatch(r) })
	} else {
		h.after(r, h.nextDelay, func() { h.startRound(r) })
	}
}

func (h *Hub) finishMatch(r *Room) {
	ranking := r.playerList()
	slices.SortStableFunc(ranking, func(a, b playerInfo) int { return cmp.Compare(b.Score, a.Score) })
	var winner any
	if len(ranking) > 0 && (len(ranking) < 2 || ranking[0].Score > ranking[1].Score) {
		winner = ranking[0].ID
	}
	r.broadcast(R{"type": "match_end", "winner": winner, "scores": r.scores(), "ranking": ranking})
	h.destroyRoom(r)
}

// duelGuess wird von /api/guess gerufen, nachdem die KI geantwortet hat;
// zurück kommt, was der anfragende Spieler als HTTP-Antwort bekommt.
func (h *Hub) duelGuess(code, playerID string, ai GuessResult, image string) (R, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.getRoom(code)
	if r == nil || r.players[playerID] == nil {
		return R{"error": "Raum oder Spieler unbekannt"}, ""
	}
	if r.state != "playing" {
		return R{"guesses": ai.Guesses, "comment": ai.Comment, "hit": false, "disqualified": false}, ""
	}
	p := r.players[playerID]
	if ai.WrittenText {
		p.cheats++
		r.broadcast(R{"type": "cheat_flag", "who": playerID, "nickname": p.nickname})
		if p.cheats >= 2 {
			// Runde an den punktbesten anderen (Gleichstand: keiner).
			var others []string
			for _, id := range r.order {
				if id != playerID {
					others = append(others, id)
				}
			}
			slices.SortStableFunc(others, func(a, b string) int { return cmp.Compare(r.players[b].score, r.players[a].score) })
			benef := ""
			if len(others) == 1 || (len(others) > 1 && r.players[others[0]].score > r.players[others[1]].score) {
				benef = others[0]
			}
			h.endRound(r, benef, true, "")
		}
		return R{"guesses": []Guess{}, "comment": "", "hit": false, "disqualified": true}, ""
	}
	if len(ai.Guesses) > 0 {
		top := ai.Guesses[0]
		for _, id := range r.order {
			if id != playerID {
				r.players[id].conn.push(R{"type": "opp_guess", "playerId": playerID, "nickname": p.nickname, "text": top.Term, "conf": top.Confidence})
			}
		}
	}
	hit := anyMatch(ai.Guesses, r.word)
	winID := ""
	if hit {
		winID = h.db.recordWin(r.sessionID, p.nickname, "multi", r.word, image, time.Since(r.roundStart).Seconds())
		h.endRound(r, playerID, false, image)
	}
	return R{"guesses": ai.Guesses, "comment": ai.Comment, "hit": hit, "disqualified": false}, winID
}

func (h *Hub) roomHasPlayer(code, pid any) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.getRoom(code)
	s, _ := pid.(string)
	return r != nil && s != "" && r.players[s] != nil
}

func (h *Hub) roomSessionAndWord(code any) (string, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r := h.getRoom(code); r != nil {
		return r.sessionID, r.word
	}
	return "", ""
}

// message: eine eingehende WS-Nachricht (schon als JSON-Objekt).
func (h *Hub) message(c *Conn, msg map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	typ, _ := msg["type"].(string)
	if !c.joined {
		switch typ {
		case "create":
			c.joined = true
			h.createRoom(c, msg["nickname"])
		case "join":
			c.joins++
			if c.joins > 5 {
				c.shut()
				return
			}
			before := c.room
			h.joinRoom(c, msg["code"], msg["nickname"])
			if c.room != nil && c.room != before {
				c.joined = true
			}
		case "resume":
			if h.resumeRoom(c, msg["code"], msg["playerId"]) {
				c.joined = true
			} else {
				c.shut()
			}
		default:
			c.push(R{"type": "error", "message": "Unbekannte Aktion"})
			c.shut()
		}
		return
	}
	r := c.room
	switch typ {
	case "start":
		h.startMatch(c)
	case "strokes":
		if r == nil || r.state != "playing" {
			return
		}
		st := sanitizeStrokes(msg["strokes"])
		if st == nil {
			return
		}
		if b, _ := json.Marshal(st); len(b) > 300000 {
			return
		}
		var nick any
		if p := r.players[c.player]; p != nil {
			nick = p.nickname
		}
		for _, id := range r.order {
			if id != c.player {
				r.players[id].conn.push(R{"type": "opp_strokes", "playerId": c.player, "nickname": nick, "strokes": st})
			}
		}
	case "leave":
		if r != nil {
			c.room = nil
			h.removePlayer(r, c.player)
		}
	case "ping":
		c.push(R{"type": "pong"})
	}
}

// disconnect: Platz resumeGrace lang freihalten.
func (h *Hub) disconnect(c *Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c.shut()
	r := c.room
	if r == nil {
		return
	}
	c.room = nil
	p := r.players[c.player]
	if p == nil || p.conn != c {
		return
	}
	p.connected, p.conn = false, nil
	p.removeGen++
	gen, pid := p.removeGen, c.player
	time.AfterFunc(h.grace, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if q := r.players[pid]; q != nil && q.removeGen == gen {
			h.removePlayer(r, pid)
		}
	})
	if r.state == "lobby" {
		r.lobbyUpdate()
	}
}

func (h *Hub) removePlayer(r *Room, pid string) {
	p := r.players[pid]
	if p == nil {
		return
	}
	p.removeGen++
	if p.conn != nil {
		p.conn.room = nil
	}
	delete(r.players, pid)
	r.order = slices.DeleteFunc(r.order, func(s string) bool { return s == pid })
	if r.state == "lobby" {
		if pid == r.hostID || len(r.players) == 0 {
			r.broadcast(R{"type": "error", "message": "Die Lobby wurde geschlossen."})
			h.destroyRoom(r)
		} else {
			r.broadcast(R{"type": "player_left", "playerId": pid, "nickname": p.nickname})
			r.lobbyUpdate()
		}
		return
	}
	if r.state == "done" {
		return
	}
	r.broadcast(R{"type": "player_left", "playerId": pid, "nickname": p.nickname})
	if len(r.players) < minPlayers {
		r.state = "done"
		r.timerGen++
		h.finishMatch(r)
	}
}

func (h *Hub) destroyRoom(r *Room) {
	r.timerGen++
	delete(h.rooms, r.code)
	for _, p := range r.players {
		p.removeGen++
		if p.conn != nil {
			p.conn.room = nil
		}
	}
}

// sweepLobbies: verwaiste Lobbys nach 20 min schließen (minütlich gerufen).
func (h *Hub) sweepLobbies() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.rooms {
		if r.state == "lobby" {
			r.lobbyAge++
			if r.lobbyAge > lobbyMaxMinutes {
				r.broadcast(R{"type": "error", "message": "Lobby abgelaufen"})
				h.destroyRoom(r)
			}
		}
	}
}

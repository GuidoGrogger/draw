// Ruft Claude auf — so schnell wie möglich:
//  1. Bevorzugt DIREKT über die Messages-API (ein HTTP-Aufruf). Auth:
//     ANTHROPIC_API_KEY oder das Plan-Kontingent-OAuth-Token (Bearer +
//     oauth-Beta-Header, wie Claude Code selbst).
//  2. Rückfall: die `claude`-CLI (früher das Agent SDK, das sie auch nur
//     startete) mit `--input-format stream-json` — so geht das Bild als
//     Content-Block hinein, eine einzige Modell-Runde ohne Werkzeuge.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var errBusy = errors.New("busy")

const systemPrompt = `Du bist der Ratemeister in einem Zeichenspiel ("Montagsmaler").
Ein Mensch hat mit der Maus/dem Finger einen Begriff auf eine weiße Leinwand gemalt.
Deine Aufgabe:
1. Schau dir die Zeichnung genau an und rate, welcher Begriff gemeint ist.
2. Betrugserkennung (sei ZURÜCKHALTEND, im Zweifel KEIN Betrug): Melde nur dann Betrug,
   wenn eindeutig lesbare Buchstaben, Wörter oder Zahlen im Bild stehen, die den Begriff
   verraten. Handgemalte Zeichnungen sind ungenau - krumme, zackige oder ausgefranste
   Linien, Schraffuren, Pfeile, Kreuze, geometrische Formen oder einzelne mehrdeutige
   Kritzel sind KEIN Text. Nur wenn du ein Wort tatsächlich LESEN kannst, ist es Betrug.
   Gib deine Sicherheit als written_text_confidence (0-100) an: 0 = sicher kein Text,
   100 = eindeutig lesbares Wort. Setze written_text nur auf true, wenn du dir sehr
   sicher bist (Sicherheit >= 80).
3. Antworte AUSSCHLIESSLICH mit einem JSON-Objekt, ohne Markdown, ohne Erklärung davor
   oder danach, in exakt diesem Format:
{"guesses":[{"term":"Begriff1","confidence":85},{"term":"Begriff2","confidence":40},{"term":"Begriff3","confidence":20}],"written_text":false,"written_text_confidence":0,"comment":"kurzer witziger Kommentar (max 10 Wörter)"}

Regeln für guesses: 1-3 deutsche Begriffe (einzelne Substantive oder Tätigkeiten),
sortiert nach Wahrscheinlichkeit, confidence 0-100.
WICHTIG: Die gesuchten Begriffe sind einfache Alltagswörter, wie man sie in einem
Familien-Zeichenspiel malt — Tiere, Gegenstände, Natur, Essen, Aktivitäten oder
einfache abstrakte Begriffe (z.B. Urlaub, Musik). Rate NIEMALS Fachbegriffe aus
Biologie, Technik oder Wissenschaft (kein "Euglena", kein "Mitochondrium") —
wenn etwas wie eine Zelle aussieht, ist es eher ein Spiegelei oder ein Auge.
Wenn du gar nichts erkennst: leere guesses-Liste und ehrlicher Kommentar.`

// Nur wenn die KI sich sehr sicher ist, dass echter Text im Bild steht, zählt
// es als Betrug — zackige Zeichenlinien werden so nicht fälschlich geflaggt.
const cheatConfidenceThreshold = 80

// Rückfall-Kostenschätzung (Haiku 4.5: $1 Input / $5 Output je Mio. Tokens).
const priceIn, priceOut = 1 / 1e6, 5 / 1e6

const maxConcurrent = 3

var fakeWords = []string{"Katze", "Haus", "Sonne", "Rakete", "Pilz", "Anker"}

type GuessResult struct {
	Guesses     []Guess
	WrittenText bool
	Comment     string
	CostUSD     float64
	DurationMs  int64
	Model       string
}

type Guesser struct {
	Model, APIKey, OAuth, DirectURL, ClaudeBin string
	Fake, FakeAlwaysHit                        bool
	HTTP                                       *http.Client

	running       atomic.Int32
	mu            sync.Mutex
	directOffTill time.Time
}

func newGuesser() *Guesser {
	base := os.Getenv("ANTHROPIC_BASE_URL")
	if base == "" {
		base = "https://api.anthropic.com"
	}
	g := &Guesser{
		Model: os.Getenv("GUESS_MODEL"), APIKey: os.Getenv("ANTHROPIC_API_KEY"),
		OAuth: os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"), DirectURL: base + "/v1/messages",
		ClaudeBin: os.Getenv("CLAUDE_BIN"),
		Fake:      os.Getenv("FAKE_GUESSER") == "1", FakeAlwaysHit: os.Getenv("FAKE_ALWAYS_HIT") == "1",
		HTTP: &http.Client{Timeout: 30 * time.Second},
	}
	if g.Model == "" {
		g.Model = "claude-haiku-4-5"
	}
	if g.ClaudeBin == "" {
		g.ClaudeBin = "claude"
	}
	return g
}

// Guess liefert das Ergebnis; hintWord zählt nur im FAKE-Modus.
func (g *Guesser) Guess(ctx context.Context, imageDataURL string, exclude []string, hintWord string) (GuessResult, error) {
	if g.Fake {
		time.Sleep(150 * time.Millisecond)
		term := fakeWords[rand.IntN(len(fakeWords))]
		if g.FakeAlwaysHit && hintWord != "" {
			term = hintWord
		}
		return GuessResult{Guesses: []Guess{{term, 77}}, Comment: "Fake-Modus – keine echte KI", CostUSD: 0.0042, DurationMs: 150, Model: "fake"}, nil
	}
	if g.running.Add(1) > maxConcurrent {
		g.running.Add(-1)
		return GuessResult{}, errBusy
	}
	defer g.running.Add(-1)
	return g.run(ctx, imageDataURL, exclude)
}

var dataURLRe = regexp.MustCompile(`^data:image/(png|jpeg);base64,(.+)$`)

// excludeHint: nur die EXAKTEN Begriffe ausschließen — verwandte oder
// genauere bleiben erlaubt ("Ei" falsch → "Spiegelei" muss gehen).
func excludeHint(terms []string) string {
	var t []string
	for _, s := range terms {
		if s = strings.TrimSpace(s); s != "" {
			t = append(t, cutUTF16(s, 60))
		}
		if len(t) >= 30 {
			break
		}
	}
	if len(t) == 0 {
		return ""
	}
	return " Diese exakten Begriffe wurden schon geraten und waren FALSCH: " +
		strings.Join(t, ", ") + ". Nenne genau diese Wörter nicht erneut. Verwandte, genauere " +
		`oder zusammengesetzte Begriffe sind aber ausdrücklich ERLAUBT und oft richtig ` +
		`(war "Ei" falsch, kann "Spiegelei" die Lösung sein). Bleib bei einfachen ` +
		`Alltagswörtern zu dem, was du im Bild siehst — weiche NICHT auf exotische ` +
		`oder wissenschaftliche Begriffe aus, nur weil die naheliegenden schon dabei waren.`
}

func (g *Guesser) run(ctx context.Context, imageDataURL string, exclude []string) (GuessResult, error) {
	m := dataURLRe.FindStringSubmatch(imageDataURL)
	if m == nil {
		return GuessResult{}, errors.New("Ungültiges Bildformat")
	}
	mediaType := "image/jpeg"
	if m[1] == "png" {
		mediaType = "image/png"
	}
	if len(m[2]) > 3*1024*1024 {
		return GuessResult{}, errors.New("Bild zu groß")
	}
	start := time.Now()
	content := []R{
		{"type": "image", "source": R{"type": "base64", "media_type": mediaType, "data": m[2]}},
		{"type": "text", "text": "Bewerte diese Zeichnung wie im Systemprompt beschrieben. Antworte nur mit dem JSON." + excludeHint(exclude)},
	}
	g.mu.Lock()
	directOK := (g.APIKey != "" || g.OAuth != "") && time.Now().After(g.directOffTill)
	g.mu.Unlock()
	if directOK {
		r, err := g.direct(ctx, content, start)
		if err == nil {
			return r, nil
		}
		var se *statusErr
		if errors.As(err, &se) && (se.status == 401 || se.status == 403) {
			g.mu.Lock()
			g.directOffTill = time.Now().Add(time.Hour)
			g.mu.Unlock()
			log.Printf("Direkt-API nicht erlaubt (%d) — nutze die claude-CLI (erneuter Versuch in 1 h).", se.status)
		} else {
			log.Printf("Direkt-API fehlgeschlagen: %v — Rückfall auf die claude-CLI.", err)
		}
	}
	return g.viaCLI(ctx, content, start)
}

type statusErr struct {
	status int
	body   string
}

func (e *statusErr) Error() string { return fmt.Sprintf("Messages-API %d: %s", e.status, e.body) }

type usage struct {
	InputTokens              float64 `json:"input_tokens"`
	OutputTokens             float64 `json:"output_tokens"`
	CacheCreationInputTokens float64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     float64 `json:"cache_read_input_tokens"`
}

func estimateCost(u *usage) float64 {
	if u == nil {
		return 0
	}
	return (u.InputTokens+u.CacheCreationInputTokens+u.CacheReadInputTokens)*priceIn + u.OutputTokens*priceOut
}

func (g *Guesser) direct(ctx context.Context, content []R, start time.Time) (GuessResult, error) {
	body, _ := json.Marshal(R{
		"model": g.Model, "max_tokens": 300, "system": systemPrompt,
		"messages": []R{{"role": "user", "content": content}},
	})
	req, _ := http.NewRequestWithContext(ctx, "POST", g.DirectURL, bytes.NewReader(body))
	req.Header.Set("content-type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	if g.APIKey != "" {
		req.Header.Set("x-api-key", g.APIKey)
	} else {
		req.Header.Set("authorization", "Bearer "+g.OAuth)
		req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	}
	res, err := g.HTTP.Do(req)
	if err != nil {
		return GuessResult{}, err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		return GuessResult{}, &statusErr{res.StatusCode, string(b)}
	}
	var msg struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage *usage `json:"usage"`
	}
	if err := json.NewDecoder(res.Body).Decode(&msg); err != nil {
		return GuessResult{}, err
	}
	var text strings.Builder
	for _, b := range msg.Content {
		if b.Type == "text" {
			text.WriteString(b.Text)
		}
	}
	r := parseGuessJSON(text.String())
	r.CostUSD, r.DurationMs, r.Model = estimateCost(msg.Usage), time.Since(start).Milliseconds(), g.Model+" (direkt)"
	return r, nil
}

// viaCLI: genau eine Nutzer-Nachricht über stdin, keine Werkzeuge
// (`--tools ""`), keine Einstellungsdateien, ein Zug.
func (g *Guesser) viaCLI(ctx context.Context, content []R, start time.Time) (GuessResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	in, _ := json.Marshal(R{"type": "user", "parent_tool_use_id": nil, "session_id": "",
		"message": R{"role": "user", "content": content}})
	cmd := exec.CommandContext(ctx, g.ClaudeBin, "-p", "--input-format", "stream-json",
		"--output-format", "stream-json", "--verbose", "--model", g.Model,
		"--system-prompt", systemPrompt, "--tools", "", "--max-turns", "1", "--setting-sources", "")
	cmd.Stdin = bytes.NewReader(append(in, '\n'))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return GuessResult{}, err
	}
	if err := cmd.Start(); err != nil {
		return GuessResult{}, fmt.Errorf("claude-cli: %w", err)
	}
	var text string
	var cost float64
	var resErr error
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64*1024), 16<<20)
	for sc.Scan() {
		var m struct {
			Type         string   `json:"type"`
			Subtype      string   `json:"subtype"`
			Result       string   `json:"result"`
			TotalCostUSD *float64 `json:"total_cost_usd"`
			Usage        *usage   `json:"usage"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil || m.Type != "result" {
			continue
		}
		if m.TotalCostUSD != nil && *m.TotalCostUSD > 0 {
			cost = *m.TotalCostUSD
		} else {
			cost = estimateCost(m.Usage)
		}
		if m.Subtype == "success" {
			text = m.Result
		} else {
			resErr = errors.New("KI-Fehler: " + m.Subtype)
		}
	}
	waitErr := cmd.Wait()
	switch {
	case resErr != nil:
		return GuessResult{}, resErr
	case text == "" && waitErr != nil:
		s := strings.TrimSpace(stderr.String())
		if len(s) > 300 {
			s = s[:300]
		}
		return GuessResult{}, fmt.Errorf("claude-cli: %v: %s", waitErr, s)
	}
	r := parseGuessJSON(text)
	r.CostUSD, r.DurationMs, r.Model = cost, time.Since(start).Milliseconds(), g.Model
	return r, nil
}

var jsonObjRe = regexp.MustCompile(`(?s)\{.*\}`)

func clamp100(v any) float64 {
	f, ok := v.(float64)
	if !ok || math.IsNaN(f) {
		return 0
	}
	return math.Max(0, math.Min(100, f))
}

func parseGuessJSON(text string) GuessResult {
	r := GuessResult{Guesses: []Guess{}}
	m := jsonObjRe.FindString(text)
	if m == "" {
		return r
	}
	var data map[string]any
	if json.Unmarshal([]byte(m), &data) != nil {
		return r
	}
	if arr, ok := data["guesses"].([]any); ok {
		for _, v := range arr {
			gm, ok := v.(map[string]any)
			if !ok {
				continue
			}
			t, ok := gm["term"].(string)
			if !ok {
				continue
			}
			r.Guesses = append(r.Guesses, Guess{cutUTF16(t, 60), clamp100(gm["confidence"])})
			if len(r.Guesses) == 3 {
				break
			}
		}
	}
	// Betrug nur, wenn die KI Text meldet UND sich dabei sehr sicher ist.
	// Fehlt die Sicherheit (ältere Antworten), reicht das reine Flag.
	conf, hasConf := data["written_text_confidence"]
	hasConf = hasConf && conf != nil
	flag, _ := data["written_text"].(bool)
	r.WrittenText = flag && (!hasConf || clamp100(conf) >= cheatConfidenceThreshold)
	if c, ok := data["comment"].(string); ok {
		r.Comment = cutUTF16(c, 140)
	}
	return r
}

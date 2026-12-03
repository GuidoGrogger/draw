// Vergleicht KI-Guesses mit dem Zielbegriff — tolerant gegenüber
// Umlauten, Groß-/Kleinschreibung, Artikeln und kleinen Tippabweichungen.
package main

import (
	"regexp"
	"strings"
	"unicode"
)

type Guess struct {
	Term       string  `json:"term"`
	Confidence float64 `json:"confidence"`
}

var (
	artikelRe = regexp.MustCompile(`^(der|die|das|ein|eine)\s+`)
	pluralRe  = regexp.MustCompile(`(en|er|e|n|s)$`)
	umlaute   = strings.NewReplacer("ä", "ae", "ö", "oe", "ü", "ue", "ß", "ss")
)

func normalize(word string) string {
	w := artikelRe.ReplaceAllString(strings.ToLower(word), "")
	w = umlaute.Replace(w)
	var b strings.Builder
	for _, r := range w {
		if r >= 'a' && r <= 'z' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func levenshtein(a, b string) int {
	if d := len(a) - len(b); d > 2 || d < -2 {
		return 99
	}
	dp := make([][]int, len(a)+1)
	for i := range dp {
		dp[i] = make([]int, len(b)+1)
		dp[i][0] = i
	}
	for j := 0; j <= len(b); j++ {
		dp[0][j] = j
	}
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			c := 1
			if a[i-1] == b[j-1] {
				c = 0
			}
			dp[i][j] = min(dp[i-1][j]+1, dp[i][j-1]+1, dp[i-1][j-1]+c)
		}
	}
	return dp[len(a)][len(b)]
}

func stripPlural(w string) string { return pluralRe.ReplaceAllString(w, "") }

func isMatch(guess, target string) bool {
	g, t := normalize(guess), normalize(target)
	if g == "" || t == "" {
		return false
	}
	if g == t {
		return true
	}
	if stripPlural(g) == stripPlural(t) && len(stripPlural(t)) >= 3 {
		return true
	}
	tol := 0
	if len(t) >= 8 {
		tol = 2
	} else if len(t) >= 5 {
		tol = 1
	}
	return tol > 0 && levenshtein(g, t) <= tol
}

func anyMatch(guesses []Guess, target string) bool {
	for _, g := range guesses {
		if isMatch(g.Term, target) {
			return true
		}
	}
	return false
}

// sanitizeExcludeTerms: die client-gelieferte Ausschlussliste absichern.
// Legitim sind nur Begriffe, die die KI selbst geraten hat — einzelne Wörter.
// Sätze, Steuer- oder Sonderzeichen fliegen raus, denn die Liste wird in den
// Claude-Prompt eingebettet und im Multiplayer kennt jeder Spieler das
// Zielwort — freier Text wäre ein Kanal für Prompt-Injection.
func sanitizeExcludeTerms(raw any) []string {
	arr, _ := raw.([]any)
	out := []string{}
	for _, v := range arr {
		s, ok := v.(string)
		if !ok {
			continue
		}
		t := strings.TrimSpace(s)
		if t == "" || len([]rune(t)) > 40 || !wortOnly(t) {
			continue
		}
		out = append(out, t)
		if len(out) >= 30 {
			break
		}
	}
	return out
}

func wortOnly(s string) bool {
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '-' {
			return false
		}
	}
	return true
}

// filterRepeats entfernt Guesses, die (normalisiert) exakt einem bereits
// falsch geratenen Begriff entsprechen — die können kein Treffer sein.
func filterRepeats(guesses []Guess, exclude []string) []Guess {
	ex := map[string]bool{}
	for _, t := range exclude {
		if n := normalize(t); n != "" {
			ex[n] = true
		}
	}
	if len(ex) == 0 {
		return guesses
	}
	out := []Guess{}
	for _, g := range guesses {
		if !ex[normalize(g.Term)] {
			out = append(out, g)
		}
	}
	return out
}

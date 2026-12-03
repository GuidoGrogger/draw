// Die Wortliste lebt EINMAL: in web/src/words.js, denn das Frontend braucht
// sie für den Solo-Modus. Der Server liest dieselbe Datei beim Start und
// nimmt die Zeichenketten im WORDS-Objekt (die Kategorienamen sind dort
// ungequotete Schlüssel). Eine Datei ohne Wörter hält den Start an.
package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strings"
)

var wordRe = regexp.MustCompile(`"([^"\\]+)"`)

func loadWords(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s := string(b)
	i := strings.Index(s, "WORDS = {")
	j := strings.Index(s, "\n};")
	if i < 0 || j < i {
		return nil, fmt.Errorf("%s: kein WORDS-Objekt", path)
	}
	var out []string
	for _, m := range wordRe.FindAllStringSubmatch(s[i:j], -1) {
		out = append(out, m[1])
	}
	if len(out) < 10 {
		return nil, fmt.Errorf("%s: nur %d Wörter gefunden", path, len(out))
	}
	return out, nil
}

func pickWord(all, exclude []string) string {
	pool := []string{}
	for _, w := range all {
		if !slices.Contains(exclude, w) {
			pool = append(pool, w)
		}
	}
	if len(pool) == 0 {
		pool = all
	}
	return pool[rand.IntN(len(pool))]
}

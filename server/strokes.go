// Serverseitige Validierung von Stroke-Daten aus dem Client (Feed-Replay und
// Live-Ansicht der Mitspieler). Ohne Prüfung könnten manipulierte Strokes das
// Rendering aller anderen Clients crashen oder als Müll in der Datenbank
// landen. Liefert eine bereinigte Kopie oder nil bei Unbrauchbarem.
package main

import (
	"math"
	"regexp"
)

const (
	maxStrokes         = 600
	maxPointsPerStroke = 2000
	maxStrokeSize      = 60 // größter Radierer im Client: 12 * 4 = 48
)

var colorRe = regexp.MustCompile(`(?i)^#[0-9a-f]{3,8}$`)

type Stroke struct {
	Color  string     `json:"color"`
	Size   float64    `json:"size"`
	Points [][2]int64 `json:"points"`
}

// num macht, was JavaScripts Number() mit JSON-Werten tut — soweit es hier zählt.
func num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsInf(x, 0) && !math.IsNaN(x)
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case nil:
		return 0, true
	}
	return 0, false
}

func roundJS(f float64) int64 { return int64(math.Floor(f + 0.5)) }

func sanitizeStrokes(raw any) []Stroke {
	arr, ok := raw.([]any)
	if !ok || len(arr) > maxStrokes {
		return nil
	}
	out := make([]Stroke, 0, len(arr))
	for _, sv := range arr {
		s, ok := sv.(map[string]any)
		if !ok {
			return nil
		}
		pts, ok := s["points"].([]any)
		if !ok || len(pts) == 0 || len(pts) > maxPointsPerStroke {
			return nil
		}
		st := Stroke{Color: "#111111", Size: 5, Points: make([][2]int64, 0, len(pts))}
		for _, pv := range pts {
			p, ok := pv.([]any)
			if !ok {
				return nil
			}
			var x, y any
			if len(p) > 0 {
				x = p[0]
			}
			if len(p) > 1 {
				y = p[1]
			}
			fx, ok1 := num(x)
			fy, ok2 := num(y)
			if !ok1 || !ok2 || len(p) < 2 {
				return nil
			}
			st.Points = append(st.Points, [2]int64{roundJS(fx), roundJS(fy)})
		}
		if c, ok := s["color"].(string); ok && colorRe.MatchString(c) {
			st.Color = c
		}
		if f, ok := s["size"].(float64); ok {
			st.Size = math.Min(math.Max(f, 1), maxStrokeSize)
		}
		out = append(out, st)
	}
	return out
}

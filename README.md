# 🎨 Draw & Guess

Male einen Begriff – **Claude errät ihn**. Solo gegen die Uhr oder im
Multiplayer mit Freunden: Wer kann der KI schneller zeigen, welcher Begriff
gemeint ist?

Läuft auf **https://draw.grogger.de** — nginx liefert dort sowohl das
statische Frontend als auch das Backend (`/api` + `/ws`) aus.

## Wie es funktioniert

- **Frontend** (`web/`): statische Seite ohne Build-Schritt. Zeichencanvas
  (nur Freihand-Strokes – kein Text-Tool, kein Bild-Import), Solo-Modus und
  Multiplayer. Die App ist offen — kein Zugangscode; sie wird nur per Link
  an Freunde und Bekannte verteilt, der Kostenschutz liegt serverseitig im
  Monatslimit und Rate-Limiting. Der Begriff steht **unter** der
  Zeichenfläche (auf dem Handy verdeckte ihn sonst ein Overlay).
- **Nickname & Feed**: Vor dem Spielen kann ein Nickname eingegeben werden
  (leer → anonymer Name wie „Flinker Fuchs 42"). Die Startseite zeigt einen
  **Social-Feed** der zuletzt gewonnenen Runden: Zeichnung (animiertes
  Stroke-Replay), Begriff, Spieler und benötigte Zeit. Im UI steht ein
  Hinweis, dass Name und Siege öffentlich angezeigt werden können.
- **Backend** (`server/`): Go-Dienst mit **SQLite** (`modernc.org/sqlite`,
  reines Go; `DB_PATH`, Standard `server/data/draw-guess.sqlite`). Bis
  2026-12 war es Node — Schema, Datei und HTTP-/WS-Vertrag sind dieselben.
  - `POST /api/guess` schickt den Canvas-Snapshot als Bild-Content-Block
    direkt an **Claude** (Modell: Haiku 4.5, konfigurierbar) — ein Aufruf
    der Messages-API, eine Modell-Runde ohne Tools. So wird das
    **Plan-Kontingent** genutzt (`CLAUDE_CODE_OAUTH_TOKEN`), alternativ
    ein API-Key; ist der Direktweg nicht erlaubt, springt die `claude`-CLI
    ein (im Image enthalten).
    Die **Kosten jedes Checks** (`total_cost_usd`) werden pro Session in der
    DB festgehalten.
  - **Monatslimit**: Standard **20 €/Monat** (im Admin-Backend änderbar).
    Ist es erreicht, pausieren die KI-Checks bis zum Monatswechsel (HTTP 503).
  - Antwort ist strukturiert: Top-3-Guesses mit Konfidenz, ein Kommentar und
    ein **Fraud-Check** (`written_text`): Steht Text/Buchstaben im Bild, zählt
    der Check nicht — im Multiplayer gibt es beim zweiten Versuch Rundenverlust.
  - `GET /api/feed`: öffentliche Liste gewonnener Runden für die Startseite.
  - `WS /ws`: Multiplayer-Relay (siehe unten).
- **Admin-Backend** (`/admin`, geschützt über `ADMIN_CODE`): Kosten pro
  Tag/Monat als Diagramm, Monats-Meter gegen das Limit, Limit & €/$-Kurs
  einstellbar, Liste der letzten Sessions mit Kosten.

## Multiplayer

1. Im Menü **„Multiplayer starten"** → Lobby mit Raumcode.
2. **📤 Einladungslink teilen** (auf dem Handy über den „Teilen mit …"-Dialog,
   sonst Zwischenablage). Eingeladene klicken nur auf den Link, geben optional
   einen Nickname ein und sind drin. Es können mehrere
   Personen eingeladen werden (bis 8).
3. **Der Host entscheidet, wann es losgeht** (Start-Button ab 2 Spielern).
4. Alle malen **denselben Begriff**; die Zeichnungen der Mitspieler erscheinen
   live in kleinen Canvases unter dem eigenen Zeichenfeld. Wessen Zeichnung
   Claude zuerst erkennt, gewinnt die Runde (10 Runden pro Match).

## Spielablauf

1. Begriff wird angezeigt, 180 s Timer (Multiplayer: 90 s).
2. Alle 15 s geht ein Snapshot an Claude — aber nur, wenn sich die
   Zeichnung geändert hat. Eine Mini-Vorschau zeigt genau das Bild,
   das Claude zuletzt gesehen hat.
3. Claudes Vermutungen erscheinen live im Feed; im Multiplayer sieht man auch
   die Top-Guesses der anderen. Bereits geratene, falsche Begriffe merkt sich
   das Spiel und schließt sie beim nächsten Check aus.
4. Treffer: Solo → Punkte = Restzeit (+Bonus für Ersterkennung); der Sieg
   landet mit Bild, Begriff und Zeit im Startseiten-Feed.
   Multiplayer → Rundensieg, Ranking nach 10 Runden.

## Lokal entwickeln

```bash
cd server && go test ./...
ADMIN_CODE=admin CLAUDE_CODE_OAUTH_TOKEN=... go run .
# → http://127.0.0.1:8790 (serviert auch das Frontend, /admin = Dashboard)

# Ohne echte KI testen (Fake-Guesser, kostenlos):
ADMIN_CODE=admin FAKE_GUESSER=1 FAKE_ALWAYS_HIT=1 go run .
```

Env-Variablen: `ADMIN_CODE` (Admin-Backend), `MONITORING_TOKEN` (Bearer-Token für
`GET /api/monitoring/summary`, nur Zahlen; leer = Endpunkt aus), `CLAUDE_CODE_OAUTH_TOKEN` /
`ANTHROPIC_API_KEY`, `GUESS_MODEL`, `PORT`, `DB_PATH`, `WEB_DIR`, `CLAUDE_BIN`, `BIND_ADDR`
(Default `127.0.0.1`; im Container `0.0.0.0`),
`FAKE_GUESSER` / `FAKE_ALWAYS_HIT` (nur Dev).

Alternativ als Container (`Dockerfile` im Repo-Root):

```bash
docker build -t draw-guess .
docker run --rm -p 8790:8790 -e FAKE_GUESSER=1 draw-guess
```

In Produktion läuft genau dieses Image; die Betriebs-Konfiguration (Server,
nginx, Deploy-Weg) liegt bewusst nicht in diesem öffentlichen Repo.

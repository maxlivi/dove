// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 Massimo Bollati
//
// dove: a minimal "where are we today" location tracker (one or more people).
// Receives positions in the OsmAnd/Traccar protocol (query/form or Traccar Client JSON),
// keeps a few days (one JSONL file per day), serves a web map and sends an alert
// (Telegram, email, ntfy, webhook, command) the first time each day a person
// starts moving.
package main

import (
	"bufio"
	"bytes"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const version = "1.2.1"

//go:embed index.html
var indexHTML []byte

//go:embed leaflet/leaflet.js
var leafletJS []byte

//go:embed leaflet/leaflet.css
var leafletCSS []byte

func static(ct string, b []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Write(b)
	}
}

// noCache replaces the Cache-Control of static() when the header is written.
type noCache struct{ http.ResponseWriter }

func (n noCache) Write(b []byte) (int, error) {
	n.Header().Set("Cache-Control", "no-cache")
	return n.ResponseWriter.Write(b)
}

type Point struct {
	Lat  float64 `json:"lat"`
	Lon  float64 `json:"lon"`
	T    int64   `json:"t"`             // unix seconds
	Spd  float64 `json:"spd,omitempty"` // km/h
	Acc  float64 `json:"acc,omitempty"` // metres
	Alt  float64 `json:"alt,omitempty"` // metres (0 = missing)
	Src  string  `json:"src"`           // "app" | "aprs"
	Call string  `json:"call,omitempty"`
	Dev  string  `json:"dev,omitempty"`  // person id (empty in old files = first of -devices)
	Rx   int64   `json:"rx,omitempty"`   // unix seconds: when the server received it (phone points only, 0 = unknown)
	Late bool    `json:"late,omitempty"` // API only: recorded while the phone could not send, uploaded later
}

// lateAfter: a phone point is "live" if anything was received from that phone within
// this many seconds after it was recorded.
const lateAfter = 30

// markLate flags the phone points recorded without a connection. Comparing each point with its
// own reception time is not enough: while the phone empties its buffer the fresh points queue
// behind the old ones and arrive late too, although the connection is there. So what matters is
// whether the server was receiving anything from the phone when the point was recorded.
// pts must be sorted by T; Rx is cleared (the page does not need it).
func markLate(pts []Point) {
	var rx []int64
	for _, p := range pts {
		if p.Src == "app" && p.Rx > 0 {
			rx = append(rx, p.Rx)
		}
	}
	sort.Slice(rx, func(i, j int) bool { return rx[i] < rx[j] })
	for i := range pts {
		p := &pts[i]
		if p.Src == "app" && p.Rx > 0 {
			// first reception not before the point (5 s of tolerance for clock differences)
			k := sort.Search(len(rx), func(k int) bool { return rx[k] >= p.T-5 })
			p.Late = k == len(rx) || rx[k] > p.T+lateAfter
		}
		p.Rx = 0
	}
}

// Person: today's state of one person.
type Person struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Points []Point `json:"points"`
	Last   *Point  `json:"last"`
	Stats  Stats   `json:"stats"`
}

var (
	inAddr   = flag.String("in", "0.0.0.0:5055", "listen address for positions (OsmAnd/Traccar protocol)")
	webAddr  = flag.String("web", "127.0.0.1:8083", "listen address for the web page")
	dataDir  = flag.String("dir", "/var/lib/dove", "data directory")
	devices  = flag.String("devices", "", "accepted device ids, in order (comma separated; the first is the 'owner')")
	names    = flag.String("names", "", "display names, e.g. mario=Mario,anna=Anna (default: capitalised id)")
	alertDev = flag.String("alert-devices", "", "people who trigger the 'on the move' alert (default: only the first of -devices)")
	maxAcc   = flag.Float64("max-acc", 200, "drop points with worse accuracy (m)")
	keepDays = flag.Int("keep", 3, "days of data to keep")
	moveM    = flag.Float64("move-m", 150, "distance from the first point of the day that counts as 'on the move' (m)")
	moveKmh  = flag.Float64("move-kmh", 6, "speed that counts as 'on the move' (km/h)")
	link     = flag.String("link", "", "public address of the page (the token is appended automatically)")
	tokFile  = flag.String("token-file", "/etc/dove/token", "file with the secret token of the web page")
	tz       = flag.String("tz", "Europe/Rome", "time zone for the calendar day")
	message  = flag.String("message", "🚶 {name} is on the move. See where: {link}", "alert text ({name} {link} {lat} {lon} {time})")
	title    = flag.String("title", "{name} is on the move", "email subject / ntfy title")
	cfgFile  = flag.String("c", "", "configuration file (see dove.conf.example)")
	testMode = flag.Bool("test", false, "send a test alert on every channel, report which ones work, and exit")
)

var (
	mu      sync.Mutex
	loc     *time.Location
	token   string
	pageURL string
	order   []string               // ids in -devices order
	people  = map[string]*Person{} // id -> state
	alertOn = map[string]bool{}
	today   string
)

func dayOf(t time.Time) string { return t.In(loc).Format("2006-01-02") }

func dayFile(d string) string { return filepath.Join(*dataDir, d+".jsonl") }

// rollDay switches to a new day if needed (call with mu held).
func rollDay() {
	d := dayOf(time.Now())
	if d == today {
		return
	}
	today = d
	for _, pe := range people {
		pe.Points = nil
	}
	if f, err := os.Open(dayFile(d)); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			var p Point
			if json.Unmarshal(sc.Bytes(), &p) == nil {
				if p.Dev == "" {
					p.Dev = order[0]
				}
				if pe := people[p.Dev]; pe != nil {
					pe.Points = append(pe.Points, p)
				}
			}
		}
		f.Close()
	}
	for _, pe := range people {
		sort.Slice(pe.Points, func(i, j int) bool { return pe.Points[i].T < pe.Points[j].T })
	}
	prune()
}

func prune() {
	files, _ := filepath.Glob(filepath.Join(*dataDir, "????-??-??.jsonl"))
	limit := time.Now().In(loc).AddDate(0, 0, -*keepDays).Format("2006-01-02")
	for _, f := range files {
		if strings.TrimSuffix(filepath.Base(f), ".jsonl") < limit {
			os.Remove(f)
		}
	}
}

func haversine(a, b Point) float64 {
	const r = 6371000.0
	la1, la2 := a.Lat*math.Pi/180, b.Lat*math.Pi/180
	dla, dlo := la2-la1, (b.Lon-a.Lon)*math.Pi/180
	h := math.Sin(dla/2)*math.Sin(dla/2) + math.Cos(la1)*math.Cos(la2)*math.Sin(dlo/2)*math.Sin(dlo/2)
	return 2 * r * math.Asin(math.Sqrt(h))
}

func num(s string) (float64, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
}

func parseTime(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Now().Unix()
	}
	if f, ok := num(s); ok {
		if f > 1e12 { // milliseconds
			f /= 1000
		}
		return int64(f)
	}
	for _, l := range []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(l, s); err == nil {
			return t.Unix()
		}
	}
	return time.Now().Unix()
}

// parse extracts id and point from query/form (OsmAnd) or JSON (Traccar Client 9+).
func parse(r *http.Request) (string, Point, error) {
	var p Point
	body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")) {
		var j struct {
			DeviceID string `json:"device_id"`
			Location struct {
				Timestamp string `json:"timestamp"`
				Coords    struct {
					Latitude, Longitude, Speed, Accuracy, Altitude float64
				} `json:"coords"`
			} `json:"location"`
		}
		if err := json.Unmarshal(body, &j); err != nil {
			return "", p, err
		}
		c := j.Location.Coords
		p = Point{Lat: c.Latitude, Lon: c.Longitude, T: parseTime(j.Location.Timestamp), Acc: c.Accuracy, Alt: c.Altitude, Src: "app"}
		if c.Speed > 0 {
			p.Spd = c.Speed * 3.6 // m/s
		}
		return strings.ToLower(strings.TrimSpace(j.DeviceID)), p, nil
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ParseForm()
	v := r.Form
	id := v.Get("id")
	if id == "" {
		id = v.Get("deviceid")
	}
	id = strings.ToLower(strings.TrimSpace(id))
	lat, ok1 := num(v.Get("lat"))
	lon, ok2 := num(v.Get("lon"))
	if !ok1 || !ok2 {
		return id, p, fmt.Errorf("missing lat/lon")
	}
	p = Point{Lat: lat, Lon: lon, T: parseTime(v.Get("timestamp")), Src: "app"}
	if s, ok := num(v.Get("speed")); ok && s > 0 {
		p.Spd = s * 1.852 // knots
	}
	if a, ok := num(v.Get("accuracy")); ok {
		p.Acc = a
	}
	if a, ok := num(v.Get("altitude")); ok {
		p.Alt = a
	}
	src, call := v.Get("source"), v.Get("aprs_call")
	if at := v.Get("attributes"); at != "" { // forwarded by Traccar: {attributes} as JSON
		var m map[string]any
		if json.Unmarshal([]byte(at), &m) == nil {
			src, _ = m["source"].(string)
			call, _ = m["aprs_call"].(string)
		}
	}
	if src == "aprs" {
		p.Src = "aprs"
		p.Call = call
	}
	return id, p, nil
}

func ingest(w http.ResponseWriter, r *http.Request) {
	id, p, err := parse(r)
	// always answer 200, even for dropped points: otherwise the app retries forever
	defer w.WriteHeader(http.StatusOK)
	if err != nil {
		log.Printf("dropped (%v) from %s", err, r.RemoteAddr)
		return
	}
	addPoint(id, p, r.RemoteAddr)
}

// addPoint validates a point (from a phone or from APRS-IS) and adds it to the person's track.
func addPoint(id string, p Point, from string) {
	pe := people[id]
	if pe == nil {
		log.Printf("unknown device %q from %s", id, from)
		return
	}
	switch {
	case math.Abs(p.Lat) < 0.01 && math.Abs(p.Lon) < 0.01:
		log.Printf("%s %s: 0,0 position dropped", id, p.Src)
		return
	case math.Abs(p.Lat) > 90 || math.Abs(p.Lon) > 180:
		log.Printf("%s %s: coordinates out of range", id, p.Src)
		return
	case p.Acc > *maxAcc:
		log.Printf("%s %s: accuracy %.0fm dropped", id, p.Src, p.Acc)
		return
	}
	mu.Lock()
	defer mu.Unlock()
	rollDay()
	p.Dev = id
	if p.Src == "app" {
		p.Rx = time.Now().Unix()
	}
	if l := pe.Last; l != nil && p.T <= l.T && p.Lat == l.Lat && p.Lon == l.Lon {
		return // duplicate
	}
	if dayOf(time.Unix(p.T, 0)) == today {
		if f, err := os.OpenFile(dayFile(today), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0640); err == nil {
			b, _ := json.Marshal(p)
			f.Write(append(b, '\n'))
			f.Close()
		}
		pts := append(pe.Points, p)
		if n := len(pts); n > 1 && pts[n-1].T < pts[n-2].T { // late APRS point
			sort.Slice(pts, func(i, j int) bool { return pts[i].T < pts[j].T })
		}
		pe.Points = pts
	}
	if pe.Last == nil || p.T >= pe.Last.T {
		cp := p
		pe.Last = &cp
		if b, err := json.Marshal(p); err == nil {
			os.WriteFile(lastFile(id), b, 0640)
		}
	}
	checkMoving(pe)
}

func lastFile(id string) string  { return filepath.Join(*dataDir, "last-"+id+".json") }
func alertFile(id string) string { return filepath.Join(*dataDir, "alert-"+id+".last") }

// checkMoving: first movement of the day -> alert (call with mu held).
func checkMoving(pe *Person) {
	points := pe.Points
	if len(notifiers) == 0 || !alertOn[pe.ID] || len(points) == 0 {
		return
	}
	stamp := alertFile(pe.ID)
	if b, _ := os.ReadFile(stamp); strings.TrimSpace(string(b)) == today {
		return
	}
	first, cur := points[0], points[len(points)-1]
	d := haversine(first, cur)
	if d < *moveM && cur.Spd < *moveKmh {
		return
	}
	os.WriteFile(stamp, []byte(today+"\n"), 0640) // before sending: never twice
	log.Printf("%s on the move (%.0fm, %.0fkm/h): alert on %d channels", pe.ID, d, cur.Spd, len(notifiers))
	go notifyAll(makeEvent("moving", pe, cur), true)
}

func makeEvent(kind string, pe *Person, p Point) Event {
	ev := Event{Kind: kind, ID: pe.ID, Name: pe.Name, Lat: p.Lat, Lon: p.Lon, T: p.T, Link: pageURL}
	r := strings.NewReplacer("{name}", pe.Name, "{link}", pageURL, "{lat}", fmt.Sprintf("%.5f", p.Lat),
		"{lon}", fmt.Sprintf("%.5f", p.Lon), "{time}", time.Unix(p.T, 0).In(loc).Format("15:04"),
		"{ora}", time.Unix(p.T, 0).In(loc).Format("15:04"))
	ev.Text, ev.Title = r.Replace(*message), r.Replace(*title)
	if kind == "test" {
		ev.Text, ev.Title = "[TEST dove] "+ev.Text, "[TEST] "+ev.Title
	}
	return ev
}

type Stats struct {
	Km     float64 `json:"km"`
	Up     float64 `json:"up"`
	Down   float64 `json:"down"`
	HasAlt bool    `json:"has_alt"`
}

// stats: km summing steps >= 15 m (below that it is noise while standing still);
// elevation gain/loss with 10 m hysteresis on GPS altitude.
func stats(pts []Point) Stats {
	const minStep, hyst = 15.0, 10.0
	var s Stats
	var ref *Point
	var altRef float64
	haveAlt := false
	for i := range pts {
		p := pts[i]
		if ref == nil {
			ref = &pts[i]
		} else if d := haversine(*ref, p); d >= minStep {
			s.Km += d / 1000
			ref = &pts[i]
		}
		if p.Alt == 0 {
			continue
		}
		if !haveAlt {
			altRef, haveAlt, s.HasAlt = p.Alt, true, true
			continue
		}
		if dz := p.Alt - altRef; dz >= hyst {
			s.Up += dz
			altRef = p.Alt
		} else if dz <= -hyst {
			s.Down -= dz
			altRef = p.Alt
		}
	}
	s.Km = math.Round(s.Km*10) / 10
	s.Up, s.Down = math.Round(s.Up), math.Round(s.Down)
	return s
}

// readDay reads the points of a past day from its file, by person.
func readDay(d string) map[string][]Point {
	out := map[string][]Point{}
	f, err := os.Open(dayFile(d))
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var p Point
		if json.Unmarshal(sc.Bytes(), &p) == nil {
			if p.Dev == "" {
				p.Dev = order[0]
			}
			out[p.Dev] = append(out[p.Dev], p)
		}
	}
	return out
}

// apiToday: ?range=today (default) | yesterday | 3d (today + the 2 days before).
func apiToday(w http.ResponseWriter, r *http.Request) {
	rng := r.URL.Query().Get("range")
	mu.Lock()
	rollDay()
	t0, _ := time.ParseInLocation("2006-01-02", today, loc)
	var past []string // past days to read from file, oldest first
	withToday := true
	switch rng {
	case "yesterday":
		past, withToday = []string{t0.AddDate(0, 0, -1).Format("2006-01-02")}, false
	case "3d":
		past = []string{t0.AddDate(0, 0, -2).Format("2006-01-02"), t0.AddDate(0, 0, -1).Format("2006-01-02")}
	default:
		rng = "today"
	}
	resp := struct {
		Day    string   `json:"day"`
		Range  string   `json:"range"`
		People []Person `json:"people"`
		Now    int64    `json:"now"`
	}{Day: today, Range: rng, Now: time.Now().Unix()}
	var old []map[string][]Point
	for _, d := range past {
		old = append(old, readDay(d))
	}
	for _, id := range order {
		pe := *people[id]
		var pts []Point
		for _, m := range old {
			pts = append(pts, m[id]...)
		}
		if withToday {
			pts = append(pts, pe.Points...)
		}
		sort.Slice(pts, func(i, j int) bool { return pts[i].T < pts[j].T })
		markLate(pts) // pts is a copy: the stored points keep Rx
		pe.Points = pts
		pe.Stats = stats(pts)
		resp.People = append(resp.People, pe)
	}
	b, _ := json.Marshal(resp)
	mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b)
}

// gate: the page exists only under /<token>/; everything else is 404.
func gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Referrer-Policy", "origin") // the token never reaches the tile servers
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
		if subtle.ConstantTimeCompare([]byte(parts[0]), []byte(token)) != 1 {
			http.NotFound(w, r)
			return
		}
		if len(parts) == 1 { // /<token> -> /<token>/ (URLs in the page are relative)
			http.Redirect(w, r, "/"+token+"/", http.StatusMovedPermanently)
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/" + parts[1]
		next.ServeHTTP(w, r2)
	})
}

func main() {
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "dove %s - minimal location tracker (GPL-3.0-or-later)\nusage: dove -c /etc/dove/dove.conf [-test]\n\n", version)
		flag.PrintDefaults()
	}
	showVer := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVer {
		fmt.Println("dove", version)
		return
	}
	log.SetFlags(log.LstdFlags)
	if *cfgFile != "" {
		if err := applyConfig(*cfgFile); err != nil {
			log.Fatal(err)
		}
	}
	var err error
	if loc, err = time.LoadLocation(*tz); err != nil {
		log.Fatal(err)
	}
	tb, err := os.ReadFile(*tokFile)
	token = strings.TrimSpace(string(tb))
	if err != nil || len(token) < 16 {
		log.Fatalf("token missing or too short (>=16) in %s: %v", *tokFile, err)
	}
	if *link == "" {
		*link = "http://" + *webAddr + "/"
		log.Printf("link not set: alerts will use %s (set link = public address)", *link)
	}
	pageURL = strings.TrimSuffix(*link, "/") + "/" + token + "/"
	nm := map[string]string{}
	for _, kv := range strings.Split(*names, ",") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			nm[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	for _, d := range strings.Split(*devices, ",") {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" || people[d] != nil {
			continue
		}
		n := nm[d]
		if n == "" {
			n = strings.ToUpper(d[:1]) + d[1:]
		}
		order = append(order, d)
		people[d] = &Person{ID: d, Name: n}
	}
	if len(order) == 0 {
		log.Fatal("no people: add a [people] section to the configuration file (or -devices)")
	}
	ad := *alertDev
	if ad == "" {
		ad = order[0]
	}
	for _, d := range strings.Split(ad, ",") {
		alertOn[strings.ToLower(strings.TrimSpace(d))] = true
	}
	if *testMode {
		if len(notifiers) == 0 {
			log.Fatal("no alert channel configured")
		}
		pe := people[order[0]]
		p := Point{Lat: 41.9028, Lon: 12.4964, T: time.Now().Unix()}
		if b, err := os.ReadFile(lastFile(pe.ID)); err == nil {
			json.Unmarshal(b, &p)
		}
		if n := notifyAll(makeEvent("test", pe, p), false); n > 0 {
			log.Fatalf("%d of %d channels do NOT work", n, len(notifiers))
		}
		log.Printf("all %d channels work", len(notifiers))
		return
	}
	if err := os.MkdirAll(*dataDir, 0750); err != nil {
		log.Fatal(err)
	}
	// files of the single-person version -> first person
	for old, nw := range map[string]string{"last.json": lastFile(order[0]), "alert.last": alertFile(order[0])} {
		if _, err := os.Stat(nw); os.IsNotExist(err) {
			os.Rename(filepath.Join(*dataDir, old), nw)
		}
	}
	for _, id := range order {
		if b, err := os.ReadFile(lastFile(id)); err == nil {
			var p Point
			if json.Unmarshal(b, &p) == nil {
				people[id].Last = &p
			}
		}
	}
	mu.Lock()
	rollDay()
	for _, id := range order {
		log.Printf("start: %s (%s) %d points today, alert=%v", id, people[id].Name, len(people[id].Points), alertOn[id])
	}
	for _, n := range notifiers {
		log.Printf("alert channel: %s", n.label())
	}
	log.Printf("positions on %s, web on %s", *inAddr, *webAddr)
	if len(notifiers) == 0 {
		log.Printf("no alert channel configured: no alerts will be sent")
	}
	mu.Unlock()

	if len(aprsCalls) > 0 {
		for c, id := range aprsCalls {
			if people[id] == nil {
				log.Fatalf("[aprs]: %s = %s, but %q is not in [people]", id, c, id)
			}
		}
		go aprsRun()
	}

	in := http.NewServeMux()
	in.HandleFunc("/", ingest)
	go func() { log.Fatal(http.ListenAndServe(*inAddr, in)) }()

	web := http.NewServeMux()
	web.HandleFunc("/api/today", apiToday)
	web.HandleFunc("/leaflet.js", static("application/javascript", leafletJS))
	web.HandleFunc("/leaflet.css", static("text/css", leafletCSS))
	page := static("text/html; charset=utf-8", indexHTML)
	web.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		page(noCache{w}, r) // the page itself must not be cached, or updates show up a day late
	})
	log.Fatal(http.ListenAndServe(*webAddr, gate(web)))
}

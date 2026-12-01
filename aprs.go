// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 Massimo Bollati

package main

// APRS-IS receiver: read-only connection (pass -1, it never transmits), budlist
// filter on the configured callsigns, decoding of uncompressed, compressed and
// Mic-E position reports. Points are merged into the same track as the phone.

import (
	"bufio"
	"fmt"
	"log"
	"math"
	"net"
	"strconv"
	"strings"
	"time"
)

var (
	aprsServer = "rotate.aprs2.net:14580"
	aprsLogin  = ""
	aprsCalls  = map[string]string{} // CALLSIGN-SSID -> person id
)

// aprsConfig reads the [aprs] section: server, login, and person = CALL, CALL ...
func aprsConfig(s section) error {
	for _, p := range s.kv {
		switch p[0] {
		case "server":
			aprsServer = p[1]
		case "login":
			aprsLogin = strings.ToUpper(p[1])
		default:
			for _, c := range strings.Split(p[1], ",") {
				if c = strings.ToUpper(strings.TrimSpace(c)); c != "" {
					aprsCalls[c] = p[0]
				}
			}
		}
	}
	if len(aprsCalls) == 0 {
		return fmt.Errorf("no callsign (e.g. mario = IZ0ABC-7, IZ0ABC-9)")
	}
	return nil
}

// aprsRun keeps a connection to APRS-IS open forever.
func aprsRun() {
	var calls []string
	for c := range aprsCalls {
		calls = append(calls, c)
	}
	login := aprsLogin
	if login == "" { // base callsign of the first one, with an SSID nobody transmits with
		login = strings.SplitN(calls[0], "-", 2)[0] + "-DV"
	}
	filter := "b/" + strings.Join(calls, "/")
	for {
		err := aprsSession(login, filter)
		log.Printf("APRS-IS: %v, reconnecting in 30 s", err)
		time.Sleep(30 * time.Second)
	}
}

func aprsSession(login, filter string) error {
	c, err := net.DialTimeout("tcp", aprsServer, 30*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	fmt.Fprintf(c, "user %s pass -1 vers dove %s filter %s\r\n", login, version, filter)
	log.Printf("APRS-IS: connected to %s as %s (read-only), filter %s", aprsServer, login, filter)
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 4096), 4096)
	for {
		c.SetReadDeadline(time.Now().Add(90 * time.Second)) // the server sends a keepalive every ~20 s
		if !sc.Scan() {
			if sc.Err() != nil {
				return sc.Err()
			}
			return fmt.Errorf("closed by server")
		}
		line := sc.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		src, p, ok := parseAPRS(line)
		if !ok {
			continue
		}
		id := aprsCalls[src]
		if id == "" {
			continue
		}
		p.Src, p.Call, p.T = "aprs", src, time.Now().Unix()
		addPoint(id, p, "APRS-IS")
	}
}

// parseAPRS decodes a TNC2 line "SRC>DEST,PATH:payload"; ok only for position reports.
func parseAPRS(line string) (src string, p Point, ok bool) {
	head, payload, found := strings.Cut(line, ":")
	if !found || payload == "" {
		return
	}
	src, rest, found := strings.Cut(head, ">")
	if !found {
		return
	}
	dest := strings.SplitN(rest, ",", 2)[0]
	switch payload[0] {
	case '}': // third-party: the real packet follows
		return parseAPRS(payload[1:])
	case '!', '=':
		p, ok = parsePos(payload[1:])
	case '/', '@':
		if len(payload) > 8 {
			p, ok = parsePos(payload[8:]) // 7-character timestamp
		}
	case '`', '\'', 0x1c, 0x1d:
		p, ok = parseMicE(dest, payload)
	}
	if ok && (math.IsNaN(p.Lat) || math.Abs(p.Lat) > 90 || math.Abs(p.Lon) > 180) {
		ok = false
	}
	return src, p, ok
}

func parsePos(s string) (Point, bool) {
	if len(s) >= 1 && (s[0] >= '0' && s[0] <= '9' || s[0] == ' ') {
		return parseUncompressed(s)
	}
	return parseCompressed(s)
}

// DDMM.mmN/DDDMM.mmE$ (spaces = position ambiguity, read as 0), then CSE/SPD and /A=ffffff
func parseUncompressed(s string) (Point, bool) {
	var p Point
	if len(s) < 19 {
		return p, false
	}
	amb := func(x string) string { return strings.ReplaceAll(x, " ", "0") }
	la, lo := amb(s[0:7]), amb(s[9:17])
	ns, ew := s[7], s[17]
	if la[4] != '.' || lo[5] != '.' {
		return p, false
	}
	dlat, e1 := strconv.Atoi(la[0:2])
	mlat, e2 := strconv.ParseFloat(la[2:7], 64)
	dlon, e3 := strconv.Atoi(lo[0:3])
	mlon, e4 := strconv.ParseFloat(lo[3:8], 64)
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || mlat >= 60 || mlon >= 60 {
		return p, false
	}
	p.Lat = float64(dlat) + mlat/60
	p.Lon = float64(dlon) + mlon/60
	switch ns {
	case 'S', 's':
		p.Lat = -p.Lat
	case 'N', 'n':
	default:
		return p, false
	}
	switch ew {
	case 'W', 'w':
		p.Lon = -p.Lon
	case 'E', 'e':
	default:
		return p, false
	}
	ext := s[19:]
	if len(ext) >= 7 && ext[3] == '/' {
		if c, err := strconv.Atoi(ext[0:3]); err == nil && c <= 360 {
			if k, err := strconv.Atoi(ext[4:7]); err == nil {
				p.Spd = float64(k) * 1.852
			}
		}
	}
	p.Alt = altFeet(ext)
	applyDAO(&p, ext)
	return p, true
}

// applyDAO adds the extra precision of the !DAO! extension: "!Wxy!" (digits, 0.001')
// or "!wxy!" (base 91, 0.01'/91). It moves the point away from the equator/meridian.
func applyDAO(p *Point, s string) {
	for i := 0; i+4 < len(s); i++ {
		if s[i] != '!' || s[i+4] != '!' {
			continue
		}
		d, x, y := s[i+1], s[i+2], s[i+3]
		var dlat, dlon float64
		switch {
		case d >= 'A' && d <= 'Z' && x >= '0' && x <= '9' && y >= '0' && y <= '9':
			dlat, dlon = float64(x-'0')*0.001, float64(y-'0')*0.001
		case d >= 'a' && d <= 'z' && x >= '!' && x <= '{' && y >= '!' && y <= '{':
			dlat, dlon = float64(x-33)/91*0.01, float64(y-33)/91*0.01
		default:
			continue
		}
		p.Lat += math.Copysign(dlat/60, p.Lat)
		p.Lon += math.Copysign(dlon/60, p.Lon)
		return
	}
}

// altFeet finds "/A=ffffff" (feet, may be negative) and returns metres.
func altFeet(s string) float64 {
	i := strings.Index(s, "/A=")
	if i < 0 || len(s) < i+9 {
		return 0
	}
	f, err := strconv.Atoi(s[i+3 : i+9])
	if err != nil {
		return 0
	}
	return math.Round(float64(f)*0.3048*10) / 10
}

func base91(s string) (int, bool) {
	v := 0
	for i := 0; i < len(s); i++ {
		c := int(s[i]) - 33
		if c < 0 || c > 90 {
			return 0, false
		}
		v = v*91 + c
	}
	return v, true
}

// compressed: T YYYY XXXX $ cs t (13 characters)
func parseCompressed(s string) (Point, bool) {
	var p Point
	if len(s) < 13 {
		return p, false
	}
	y, ok1 := base91(s[1:5])
	x, ok2 := base91(s[5:9])
	if !ok1 || !ok2 {
		return p, false
	}
	p.Lat = 90 - float64(y)/380926
	p.Lon = -180 + float64(x)/190463
	c, sp, t := s[10], s[11], s[12]
	if c != ' ' {
		ct := int(t) - 33
		switch {
		case ct >= 0 && (ct>>3)&3 == 2: // GGA source: cs = altitude
			if v, ok := base91(s[10:12]); ok {
				p.Alt = math.Round(math.Pow(1.002, float64(v))*0.3048*10) / 10
			}
		case c >= '!' && c <= 'z': // course/speed
			p.Spd = (math.Pow(1.08, float64(int(sp)-33)) - 1) * 1.852
		}
	}
	if p.Alt == 0 {
		p.Alt = altFeet(s[13:])
	}
	return p, true
}

// Mic-E: latitude and flags in the destination address, longitude/speed in the payload.
func parseMicE(dest, payload string) (Point, bool) {
	var p Point
	if len(dest) < 6 || len(payload) < 9 {
		return p, false
	}
	dest = dest[:6]
	digits := make([]byte, 6)
	for i := 0; i < 6; i++ {
		c := dest[i]
		switch {
		case c >= '0' && c <= '9':
			digits[i] = c
		case c >= 'A' && c <= 'J':
			digits[i] = c - 'A' + '0'
		case c >= 'P' && c <= 'Y':
			digits[i] = c - 'P' + '0'
		case c == 'K' || c == 'L' || c == 'Z': // ambiguity
			digits[i] = '0'
		default:
			return p, false
		}
	}
	d := string(digits)
	dlat, _ := strconv.Atoi(d[0:2])
	mlat, _ := strconv.Atoi(d[2:4])
	hlat, _ := strconv.Atoi(d[4:6])
	if mlat >= 60 {
		return p, false
	}
	p.Lat = float64(dlat) + (float64(mlat)+float64(hlat)/100)/60
	north := dest[3] >= 'P' && dest[3] <= 'Z' || dest[3] == 'L'
	offset := dest[4] >= 'P' && dest[4] <= 'Z' || dest[4] == 'L'
	west := dest[5] >= 'P' && dest[5] <= 'Z' || dest[5] == 'L'
	if !north {
		p.Lat = -p.Lat
	}
	b := []byte(payload)
	deg := int(b[1]) - 28
	if offset {
		deg += 100
	}
	switch {
	case deg >= 180 && deg <= 189:
		deg -= 80
	case deg >= 190 && deg <= 199:
		deg -= 190
	}
	min := int(b[2]) - 28
	if min >= 60 {
		min -= 60
	}
	hun := int(b[3]) - 28
	if deg < 0 || deg > 180 || min < 0 || min > 59 || hun < 0 || hun > 99 {
		return p, false
	}
	p.Lon = float64(deg) + (float64(min)+float64(hun)/100)/60
	if west {
		p.Lon = -p.Lon
	}
	sp, dc := int(b[4])-28, int(b[5])-28
	knots := sp*10 + dc/10
	if knots >= 800 {
		knots -= 800
	}
	if knots >= 0 {
		p.Spd = float64(knots) * 1.852
	}
	// altitude: 3 base-91 characters followed by '}' (metres + 10000), at the start of the comment
	com := payload[9:]
	if i := strings.IndexByte(com, '}'); i >= 3 && i <= 4 {
		if v, ok := base91(com[i-3 : i]); ok {
			p.Alt = float64(v - 10000)
		}
	}
	applyDAO(&p, com)
	return p, true
}

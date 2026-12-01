// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 Massimo Bollati

package main

// Differential test against aprslib: DOVE_APRS_REF=ref.json go test -run APRS -v
// ref.json = [{"raw": "...", "lat": .., "lon": .., "alt": .., "spd": .. (km/h), "fmt": ".."}, ...]

import (
	"encoding/json"
	"math"
	"os"
	"testing"
)

func TestAPRSKnown(t *testing.T) {
	cases := []struct {
		raw      string
		lat, lon float64
	}{
		{"IZ0ABC-7>APRS,WIDE1-1:!4300.00N/01236.00E>", 43, 12.6},
		{"IZ0ABC-7>APRS:=4903.50N/07201.75W-Test /A=001234", 49.058333, -72.029167},
		{"IZ0ABC-7>APRS:@092345z4903.50N/07201.75W>088/036", 49.058333, -72.029167},
		{"IZ0ABC-7>APRS:!/5L!!<*e7>7P[", 49.5, -72.75},
	}
	for _, c := range cases {
		_, p, ok := parseAPRS(c.raw)
		if !ok || math.Abs(p.Lat-c.lat) > 1e-4 || math.Abs(p.Lon-c.lon) > 1e-4 {
			t.Errorf("%s: got %v %v,%v want %v,%v", c.raw, ok, p.Lat, p.Lon, c.lat, c.lon)
		}
	}
	// Mic-E without GPS fix (destination P0PPPP) decodes to 0,0 and is then dropped by addPoint
	if _, p, ok := parseAPRS("IZ0ABC-7>P0PPPP,WIDE1-1:`(_fn\"Oj/]"); ok && (math.Abs(p.Lat) > 0.01) {
		t.Errorf("Mic-E no-fix: lat %v", p.Lat)
	}
}

func TestAPRSReference(t *testing.T) {
	f := os.Getenv("DOVE_APRS_REF")
	if f == "" {
		t.Skip("DOVE_APRS_REF not set")
	}
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	var ref []struct {
		Raw      string
		Lat, Lon *float64
		Alt, Spd *float64
		Fmt      string
	}
	if err := json.Unmarshal(b, &ref); err != nil {
		t.Fatal(err)
	}
	stats := map[string][2]int{}
	for _, r := range ref {
		_, p, ok := parseAPRS(r.Raw)
		if r.Lat == nil { // aprslib: no position (or object/item)
			continue
		}
		st := stats[r.Fmt]
		st[1]++
		good := ok && math.Abs(p.Lat-*r.Lat) < 1e-4 && math.Abs(p.Lon-*r.Lon) < 1e-4
		if good && r.Alt != nil && math.Abs(p.Alt-*r.Alt) > 1 {
			good = false
		}
		if good && r.Spd != nil && math.Abs(p.Spd-*r.Spd) > 1 {
			good = false
		}
		if good {
			st[0]++
		} else {
			t.Errorf("%s\n  got ok=%v %.6f,%.6f alt=%.1f spd=%.1f; ref %v,%v alt=%v spd=%v", r.Raw, ok, p.Lat, p.Lon, p.Alt, p.Spd, *r.Lat, *r.Lon, fv(r.Alt), fv(r.Spd))
		}
		stats[r.Fmt] = st
	}
	for k, v := range stats {
		t.Logf("%-14s %d/%d", k, v[0], v[1])
	}
}

func fv(f *float64) any {
	if f == nil {
		return nil
	}
	return *f
}

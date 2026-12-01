// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 Massimo Bollati
package main

import "testing"

func TestMarkLate(t *testing.T) {
	var pts []Point
	add := func(t, rx int64) { pts = append(pts, Point{T: t, Rx: rx, Src: "app"}) }
	for x := int64(1000); x < 1300; x += 5 { // connected
		add(x, x+1)
	}
	for x := int64(1300); x < 2200; x += 5 { // no signal: 180 points, uploaded from 2200 at 5 per second
		add(x, 2200+(x-1300)/25)
	}
	for x := int64(2200); x < 2236; x += 5 { // recorded while the buffer empties: queued behind it
		add(x, 2237)
	}
	for x := int64(2240); x < 2400; x += 5 { // connected again
		add(x, x+1)
	}
	pts = append(pts, Point{T: 2400, Src: "app"}, Point{T: 2401, Src: "aprs"}) // old file without rx, radio
	markLate(pts)
	for _, p := range pts {
		want := p.T >= 1305 && // the 5 s clock tolerance covers the first point of the hole
			p.T < 2200-lateAfter
		if p.Late != want {
			t.Errorf("t=%d late=%v, want %v", p.T, p.Late, want)
		}
		if p.Rx != 0 {
			t.Errorf("t=%d rx not cleared", p.T)
		}
	}
}

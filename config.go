// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 Massimo Bollati

package main

// Configuration file, minimal INI format:
//
//	key = value              (at the top: the same options as the command line, without "-")
//	[people]                 id = Display name, in order (the first is the "owner")
//	[aprs]                   person = CALLSIGN-SSID, ... (radio positions from APRS-IS, read-only)
//	[telegram] [email] [ntfy] [webhook] [command]
//	                         alert channels; several of the same type: [email.2], [webhook.home] ...
//
// Blank lines and comments (# or ;) are ignored. Options actually given on the command line win.
// Italian section names [persone] and [comando] are accepted as aliases.

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"strings"
)

type section struct {
	name string
	line int
	kv   [][2]string
}

func (s section) get(k string) string {
	for _, p := range s.kv {
		if p[0] == k {
			return p[1]
		}
	}
	return ""
}

func readINI(path string) ([]section, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	secs := []section{{}}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		l := strings.TrimSpace(sc.Text())
		if l == "" || l[0] == '#' || l[0] == ';' {
			continue
		}
		if l[0] == '[' && l[len(l)-1] == ']' {
			secs = append(secs, section{name: strings.ToLower(strings.TrimSpace(l[1 : len(l)-1])), line: n})
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			return nil, fmt.Errorf("%s:%d: missing '=': %q", path, n, l)
		}
		s := &secs[len(secs)-1]
		s.kv = append(s.kv, [2]string{strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)})
	}
	return secs, sc.Err()
}

// applyConfig reads the file: sets options and people, creates the channels.
func applyConfig(path string) error {
	secs, err := readINI(path)
	if err != nil {
		return err
	}
	explicit := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	for _, s := range secs {
		where := fmt.Sprintf("%s [%s] (line %d)", path, s.name, s.line)
		switch typ, _, _ := strings.Cut(s.name, "."); typ {
		case "":
			for _, p := range s.kv {
				if flag.Lookup(p[0]) == nil || p[0] == "c" || p[0] == "test" || p[0] == "version" {
					return fmt.Errorf("%s: unknown option %q", path, p[0])
				}
				if !explicit[p[0]] {
					if err := flag.Set(p[0], p[1]); err != nil {
						return fmt.Errorf("%s: %s: %v", path, p[0], err)
					}
				}
			}
		case "people", "persone":
			if explicit["devices"] {
				continue
			}
			var ids, nm []string
			for _, p := range s.kv {
				ids = append(ids, p[0])
				if p[1] != "" {
					nm = append(nm, p[0]+"="+p[1])
				}
			}
			flag.Set("devices", strings.Join(ids, ","))
			flag.Set("names", strings.Join(nm, ","))
		case "aprs":
			if err := aprsConfig(s); err != nil {
				return fmt.Errorf("%s: %v", where, err)
			}
		default:
			n, err := newNotifier(typ, s)
			if err != nil {
				return fmt.Errorf("%s: %v", where, err)
			}
			notifiers = append(notifiers, n)
		}
	}
	return nil
}

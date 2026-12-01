// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 Massimo Bollati

package main

// Alert channels: telegram, email, ntfy, webhook, command.

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Event: what happened, passed to every channel.
type Event struct {
	Kind  string  `json:"event"` // "moving" | "test"
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Lat   float64 `json:"lat"`
	Lon   float64 `json:"lon"`
	T     int64   `json:"time"`
	Link  string  `json:"link"`
	Text  string  `json:"text"`
	Title string  `json:"title"`
}

type notifier interface {
	label() string
	send(Event) error
}

var (
	notifiers []notifier
	httpc     = &http.Client{Timeout: 20 * time.Second}
)

func need(s section, keys ...string) error {
	for _, k := range keys {
		if s.get(k) == "" {
			return fmt.Errorf("missing %q", k)
		}
	}
	return nil
}

func known(s section, keys ...string) error {
	ok := map[string]bool{}
	for _, k := range keys {
		ok[k] = true
	}
	for _, p := range s.kv {
		if !ok[p[0]] {
			return fmt.Errorf("unknown key %q (allowed: %s)", p[0], strings.Join(keys, ", "))
		}
	}
	return nil
}

func newNotifier(typ string, s section) (notifier, error) {
	switch typ {
	case "telegram":
		if err := known(s, "token", "chat_id"); err != nil {
			return nil, err
		}
		return &telegramN{s.name, s.get("token"), s.get("chat_id")}, need(s, "token", "chat_id")
	case "email":
		if err := known(s, "server", "user", "password", "from", "to"); err != nil {
			return nil, err
		}
		if err := need(s, "server", "to"); err != nil {
			return nil, err
		}
		e := &emailN{name: s.name, server: s.get("server"), user: s.get("user"), pass: s.get("password"), from: s.get("from")}
		if e.from == "" {
			e.from = e.user
		}
		if !strings.Contains(e.server, ":") {
			e.server += ":587"
		}
		for _, t := range strings.Split(s.get("to"), ",") {
			if t = strings.TrimSpace(t); t != "" {
				e.to = append(e.to, t)
			}
		}
		if e.from == "" {
			return nil, fmt.Errorf("missing \"from\" (or \"user\")")
		}
		return e, nil
	case "ntfy":
		if err := known(s, "url", "token", "priority"); err != nil {
			return nil, err
		}
		n := &ntfyN{s.name, s.get("url"), s.get("token"), s.get("priority")}
		if n.prio == "" {
			n.prio = "high"
		}
		return n, need(s, "url")
	case "webhook":
		if err := known(s, "url", "header"); err != nil {
			return nil, err
		}
		return &webhookN{s.name, s.get("url"), s.get("header")}, need(s, "url")
	case "command", "comando":
		if err := known(s, "run"); err != nil {
			return nil, err
		}
		argv, err := splitArgs(s.get("run"))
		if err != nil {
			return nil, err
		}
		return &commandN{s.name, argv}, need(s, "run")
	}
	return nil, fmt.Errorf("unknown section (allowed: people, aprs, telegram, email, ntfy, webhook, command)")
}

// splitArgs splits a command line honouring "..." and '...' quotes (no shell).
func splitArgs(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	var q rune
	in := false
	for _, r := range s {
		switch {
		case q != 0 && r == q:
			q = 0
		case q != 0:
			cur.WriteRune(r)
		case r == '"' || r == '\'':
			q, in = r, true
		case r == ' ' || r == '\t':
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteRune(r)
			in = true
		}
	}
	if q != 0 {
		return nil, fmt.Errorf("unclosed quote in %q", s)
	}
	if in {
		out = append(out, cur.String())
	}
	return out, nil
}

// notifyAll sends to all channels in parallel; with retry it tries 2 more times (after 30 s and 2 min).
func notifyAll(ev Event, retry bool) (failed int) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, n := range notifiers {
		wg.Add(1)
		go func(n notifier) {
			defer wg.Done()
			var err error
			for i, wait := range []time.Duration{0, 30 * time.Second, 2 * time.Minute} {
				if i > 0 && !retry {
					break
				}
				time.Sleep(wait)
				if err = n.send(ev); err == nil {
					break
				}
				log.Printf("alert %s: attempt %d failed: %v", n.label(), i+1, err)
			}
			if err == nil {
				log.Printf("alert %s: ok", n.label())
			} else {
				mu.Lock()
				failed++
				mu.Unlock()
			}
		}(n)
	}
	wg.Wait()
	return failed
}

// HTTP error without the URL (it may contain a token)
func cleanErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func checkHTTP(resp *http.Response, err error) error {
	if err != nil {
		return cleanErr(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

type telegramN struct{ name, token, chat string }

func (t *telegramN) label() string { return t.name }
func (t *telegramN) send(ev Event) error {
	v := url.Values{"chat_id": {t.chat}, "text": {ev.Text}, "link_preview_options": {`{"is_disabled":true}`}}
	return checkHTTP(httpc.PostForm("https://api.telegram.org/bot"+t.token+"/sendMessage", v))
}

type ntfyN struct{ name, url, token, prio string }

func (n *ntfyN) label() string { return n.name }
func (n *ntfyN) send(ev Event) error {
	req, err := http.NewRequest("POST", n.url, strings.NewReader(ev.Text))
	if err != nil {
		return cleanErr(err)
	}
	req.Header.Set("Title", mime.QEncoding.Encode("utf-8", ev.Title))
	req.Header.Set("Tags", "walking")
	req.Header.Set("Priority", n.prio)
	if ev.Link != "" {
		req.Header.Set("Click", ev.Link)
	}
	if n.token != "" {
		req.Header.Set("Authorization", "Bearer "+n.token)
	}
	return checkHTTP(httpc.Do(req))
}

type webhookN struct{ name, url, header string }

func (w *webhookN) label() string { return w.name }
func (w *webhookN) send(ev Event) error {
	b, _ := json.Marshal(ev)
	req, err := http.NewRequest("POST", w.url, bytes.NewReader(b))
	if err != nil {
		return cleanErr(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if k, v, ok := strings.Cut(w.header, ":"); ok {
		req.Header.Set(strings.TrimSpace(k), strings.TrimSpace(v))
	}
	return checkHTTP(httpc.Do(req))
}

type commandN struct {
	name string
	argv []string
}

func (c *commandN) label() string { return c.name }
func (c *commandN) send(ev Event) error {
	cmd := exec.Command(c.argv[0], c.argv[1:]...)
	cmd.Stdin = strings.NewReader(ev.Text)
	cmd.Env = append(os.Environ(), "DOVE_EVENT="+ev.Kind, "DOVE_ID="+ev.ID, "DOVE_NAME="+ev.Name,
		fmt.Sprintf("DOVE_LAT=%.6f", ev.Lat), fmt.Sprintf("DOVE_LON=%.6f", ev.Lon), "DOVE_LINK="+ev.Link)
	done := make(chan struct{})
	var out []byte
	var err error
	go func() { out, err = cmd.CombinedOutput(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Minute):
		cmd.Process.Kill()
		<-done
		return fmt.Errorf("timeout")
	}
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

type emailN struct {
	name, server, user, pass, from string
	to                             []string
}

func (e *emailN) label() string { return e.name }
func (e *emailN) send(ev Event) error {
	host, port, _ := net.SplitHostPort(e.server)
	tc := &tls.Config{ServerName: host}
	var conn net.Conn
	var err error
	d := &net.Dialer{Timeout: 20 * time.Second}
	if port == "465" { // implicit TLS
		conn, err = tls.DialWithDialer(d, "tcp", e.server, tc)
	} else {
		conn, err = d.Dial("tcp", e.server)
	}
	if err != nil {
		return err
	}
	conn.SetDeadline(time.Now().Add(time.Minute))
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()
	if port != "465" {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(tc); err != nil {
				return err
			}
		} else if e.user != "" {
			return fmt.Errorf("server does not offer STARTTLS: refusing to send the password in clear")
		}
	}
	if e.user != "" {
		if err := c.Auth(smtp.PlainAuth("", e.user, e.pass, host)); err != nil {
			return err
		}
	}
	if err := c.Mail(e.from); err != nil {
		return err
	}
	for _, t := range e.to {
		if err := c.Rcpt(t); err != nil {
			return fmt.Errorf("%s: %v", t, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMIME-Version: 1.0\r\n"+
		"Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n%s\r\n",
		e.from, strings.Join(e.to, ", "), mime.QEncoding.Encode("utf-8", ev.Title),
		time.Now().Format(time.RFC1123Z), strings.ReplaceAll(ev.Text, "\n", "\r\n"))
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

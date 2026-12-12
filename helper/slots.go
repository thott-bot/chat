package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxThreads      = 20
	maxTurnEntries  = 12
	maxText         = 4000
	maxDetailItems  = 12
	maxPayloadBytes = 256 << 10
	protocolVersion = 4
	// The addon asks about a seq until it is delivered or for 2 s. It can send about 7 short packets in 2 s (15 bytes
	// per 40 ms frame).
	maxAcks = 32
)

type payload struct {
	V        int                `json:"v"`
	Rev      int64              `json:"rev,omitempty"`
	At       int64              `json:"at,omitempty"`
	Helper   string             `json:"helper,omitempty"`
	Codex    string             `json:"codex"`
	Note     string             `json:"note"`
	Starting bool               `json:"starting,omitempty"`
	SyncedAt int64              `json:"syncedAt,omitempty"`
	Acks     map[string][]int64 `json:"acks,omitempty"`
	Short    [][3]int           `json:"short,omitempty"`
	Lanes    map[string]string  `json:"lanes,omitempty"`
	Signal   *payloadSignal     `json:"signal,omitempty"`
	Models   []payloadModel     `json:"models,omitempty"`
	Projects []payloadProject   `json:"projects,omitempty"`
	Threads  []payloadThread    `json:"threads,omitempty"`
}

// payloadSignal names the signal file of each kind that the addon watches next.
type payloadSignal struct {
	Ready    int `json:"ready,omitempty"`
	Progress int `json:"progress,omitempty"`
}

type payloadModel struct {
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Default  bool     `json:"default"`
	Effort   string   `json:"effort"`
	Efforts  []string `json:"efforts"`
	Overflow bool     `json:"overflow,omitempty"`
}

type payloadProject struct {
	Label string `json:"label"`
	Cwd   string `json:"cwd"`
}

type payloadThread struct {
	ID          string           `json:"id"`
	Agent       string           `json:"agent"`
	Title       string           `json:"title"`
	State       string           `json:"state"`
	Project     string           `json:"project"`
	Cwd         string           `json:"cwd"`
	Model       string           `json:"model"`
	Effort      string           `json:"effort"`
	ContextLeft *int             `json:"contextLeft,omitempty"`
	Updated     int64            `json:"updated"`
	Unread      bool             `json:"unread"`
	Origin      string           `json:"origin,omitempty"`
	Since       int64            `json:"since,omitempty"`
	Activity    string           `json:"activity,omitempty"`
	Approval    *payloadApproval `json:"approval,omitempty"`
	Error       string           `json:"error,omitempty"`
	Turns       []payloadTurn    `json:"turns"`
}

type payloadApproval struct {
	ID      string   `json:"id"`
	Kind    string   `json:"kind"`
	Text    string   `json:"text"`
	Reason  string   `json:"reason"`
	Options []string `json:"options,omitempty"`
}

type payloadTurn struct {
	Role    string   `json:"role"`
	Text    string   `json:"text"`
	At      int64    `json:"at,omitempty"`
	Context bool     `json:"context,omitempty"`
	Items   []string `json:"items,omitempty"`
}

func marshalPlain(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

func encodePayload(p payload, size int) []byte {
	if len(p.Threads) > maxThreads {
		p.Threads = p.Threads[:maxThreads]
	}
	sanitized := capTurns(p.Threads, maxTurnEntries)
	buf := make([]payloadThread, len(sanitized))
	for _, limit := range []int{maxTurnEntries, 8, 4, 2, 1, 0} {
		if limit > 0 && rawTurnsBytes(sanitized, limit) > size {
			continue
		}
		p.Threads = sliceTurns(buf, sanitized, limit)
		if data := marshalPlain(p); len(data) <= size {
			return data
		}
	}
	p.Threads = sliceTurns(buf, sanitized, 0)
	for len(p.Threads) > 0 {
		p.Threads = p.Threads[:len(p.Threads)-1]
		if data := marshalPlain(p); len(data) <= size {
			return data
		}
	}
	return marshalPlain(p)
}

func rawTurnsBytes(threads []payloadThread, limit int) int {
	total := 0
	for _, t := range threads {
		turns := t.Turns
		if len(turns) > limit {
			turns = turns[len(turns)-limit:]
		}
		for _, turn := range turns {
			total += len(turn.Text)
			for _, item := range turn.Items {
				total += len(item)
			}
		}
	}
	return total
}

func sliceTurns(dst, src []payloadThread, limit int) []payloadThread {
	for i, t := range src {
		if len(t.Turns) > limit {
			t.Turns = t.Turns[len(t.Turns)-limit:]
		}
		dst[i] = t
	}
	return dst[:len(src)]
}

func capTurns(threads []payloadThread, limit int) []payloadThread {
	out := make([]payloadThread, len(threads))
	for i, t := range threads {
		turns := t.Turns
		if len(turns) > limit {
			turns = turns[len(turns)-limit:]
		}
		t.Title, t.Project, t.Activity, t.Error = shown(t.Title), shown(t.Project), shown(t.Activity), shown(t.Error)
		if t.Approval != nil {
			a := *t.Approval
			a.Text, a.Reason = shown(a.Text), shown(a.Reason)
			t.Approval = &a
		}
		t.Turns = make([]payloadTurn, len(turns))
		for j, turn := range turns {
			turn.Text = trimText(shown(turn.Text), maxText)
			turn.Items = slices.Clone(turn.Items[:min(len(turn.Items), maxDetailItems)])
			for k := range turn.Items {
				turn.Items[k] = shown(turn.Items[k])
			}
			t.Turns[j] = turn
		}
		out[i] = t
	}
	return out
}

func trimText(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	if limit <= 0 {
		return ""
	}
	for i := range s {
		if limit--; limit == 0 {
			return s[:i] + "…"
		}
	}
	return s
}

func luaLongString(s string) string {
	eq := "=="
	for strings.Contains(s+"]"+eq, "]"+eq+"]") {
		eq += "="
	}
	return "[" + eq + "[" + s + "]" + eq + "]"
}

func payloadLua(data []byte) []byte {
	return []byte("thott_bot_chat_receive(" + luaLongString(string(data)) + ")\n")
}

// readPayload reads the JSON inside a payload file's Lua long string.
func readPayload(path string) (payload, error) {
	var p payload
	data, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	start, end := bytes.IndexByte(data, '{'), bytes.LastIndexByte(data, '}')
	if start < 0 || end < start {
		return p, errors.New("no payload in the file")
	}
	return p, json.Unmarshal(data[start:end+1], &p)
}

type payloadWriter struct {
	path string
	rev  int64
	body []byte
}

// The rev and time stamp replace the JSON's opening brace. So the writer encodes the payload once and compares it
// without its stamp.
func (w *payloadWriter) stamp(now time.Time) (int64, []byte) {
	rev := max(w.rev+1, now.UnixMilli())
	return rev, fmt.Appendf(nil, `{"rev":%d,"at":%d,`, rev, now.Unix())
}

func (w *payloadWriter) encode(p payload, now time.Time) []byte {
	p.Rev, p.At = 0, 0
	_, stamp := w.stamp(now)
	return encodePayload(p, maxPayloadBytes-len(stamp)+1)
}

// commit writes an encoded payload unless it is the one on disk.
func (w *payloadWriter) commit(body []byte, now time.Time) (bool, error) {
	if bytes.Equal(body, w.body) {
		return false, nil
	}
	rev, stamp := w.stamp(now)
	if err := writeFileAtomic(w.path, payloadLua(append(stamp, body[1:]...))); err != nil {
		return false, err
	}
	w.rev, w.body = rev, body
	return true, nil
}

func (w *payloadWriter) write(p payload, now time.Time) (bool, error) {
	return w.commit(w.encode(p, now), now)
}

// urgentView is the part of a payload the player waits for: everything but a running task's latest step and the
// packets the app is short of. The app signals a change to it at once, and a change to a task's step every
// progressEvery. What the app is short of changes with every frame, and the addon reads it at the end of a packet's
// ack window.
func urgentView(p payload) []byte {
	p.Signal, p.Short = nil, nil
	p.Threads = capTurns(p.Threads[:min(len(p.Threads), maxThreads)], maxTurnEntries)
	for i := range p.Threads {
		t := &p.Threads[i]
		t.Activity, t.ContextLeft, t.Updated = "", nil, 0
		if t.State == "active" {
			t.Turns = nil
		}
	}
	return marshalPlain(p)
}

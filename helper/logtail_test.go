package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// testdata/log.txt holds a packet's JSON, then the lines Transport.lua wrote to the client's log for it. The client
// puts its own stamp before each line.
func realLogLines(t *testing.T) (packet, []string) {
	t.Helper()
	text, err := os.ReadFile(filepath.Join("testdata", "log.txt"))
	if err != nil {
		t.Fatal(err)
	}
	head, rest, _ := strings.Cut(string(text), "\n")
	var want packet
	if err := json.Unmarshal([]byte(strings.TrimPrefix(head, "# ")), &want); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Fields(rest) {
		lines = append(lines, "11/23 19:41:31.260  [N][Lua] "+line+"\r\n")
	}
	if len(lines) < 2 {
		t.Fatal("want a packet of two lines or more")
	}
	want.File, want.Log = "General.log", true
	return want, lines
}

func TestAPacketInTheClientsLogIsReadOnce(t *testing.T) {
	want, lines := realLogLines(t)
	path := filepath.Join(t.TempDir(), "Logs", "General.log")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	padding := "11/23 19:41:31.261  [N][Lua] TBCP" + strings.Repeat("0", 3996) + "\r\n"
	put := func(text string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(text); err != nil {
			t.Fatal(err)
		}
	}
	client := "11/23 19:40:02.118  [N] Client started\r\n"
	put(client + strings.Join(lines, "") + padding)
	tail := &logTail{path: path}
	if got := tail.read(); len(got) != 0 {
		t.Fatalf("ran a packet logged before the app started: %+v", got)
	}

	// The client writes in blocks, so a read can end inside a line.
	all := strings.Join(lines, "")
	put(all[:len(all)-200])
	if got := tail.read(); len(got) != 0 {
		t.Fatalf("read a packet before its last line was whole: %+v", got)
	}
	put(all[len(all)-200:] + strings.Repeat(padding, 25))
	got := tail.read()
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if got := tail.read(); len(got) != 0 {
		t.Fatalf("read the packet twice: %+v", got)
	}

	// The client empties its log when it starts. The file can grow past the old place before the next read.
	if err := os.WriteFile(path, []byte("11/23 20:02:10.004  [N] Client started\r\n"+strings.Repeat(padding, 60)+all), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := tail.read(); len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("a new client's log wasn't read from its start: %+v", got)
	}

	// A client that starts while the last one still writes leaves zero bytes before its first lines.
	if err := os.WriteFile(path, append(make([]byte, 4096), "11/23 20:01:59.900  [N] Old client's last line\r\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := tail.read(); len(got) != 0 {
		t.Fatalf("read past the gap: %+v", got)
	}
	if err := os.WriteFile(path, []byte("11/23 20:05:00.000  [N] Client started\r\n"+all), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := tail.read(); len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("the lines that filled the gap weren't read: %+v", got)
	}

	// Without the app, the folder is gone or the file is missing. The next file is read from its start.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := tail.read(); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
	put(all)
	if got := tail.read(); len(got) != 1 {
		t.Fatalf("a log that appeared later wasn't read: %+v", got)
	}

	damaged := strings.Replace(all, lines[1], strings.Replace(lines[1], "A", "B", 1), 1)
	put(damaged)
	if got := tail.read(); len(got) != 0 {
		t.Fatalf("ran a packet whose line was damaged: %+v", got)
	}
}

// The addon sends a packet to the log alone once the payload says the app reads its log lines. A packet that arrives
// both ways runs once, and a packet the app reads again from the start of a log never runs again.
func TestTheAppTellsTheAddonItsLogLinesArrive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Payload.lua")
	s := newSession("", map[string]string{}, func() {})
	s.writer = &payloadWriter{path: path}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	raw, out := make(chan packet, 64), make(chan packet, 64)
	go s.deliver(ctx, raw, out)
	raw <- packet{Type: "hello", Session: "s1", Seq: 1}
	if p := <-out; p.Seq != 1 {
		t.Fatalf("%+v", p)
	}
	if lanes := readPayloadFile(t, path).Lanes; len(lanes) != 0 {
		t.Fatalf("a packet read from frames reads as logged: %v", lanes)
	}
	raw <- packet{Type: "hello", Session: "s1", Seq: 1, Log: true}
	raw <- packet{Type: "reply", Session: "s1", Seq: 2, Log: true}
	if p := <-out; p.Seq != 2 {
		t.Fatalf("ran the hello twice: %+v", p)
	}
	if lanes := readPayloadFile(t, path).Lanes; lanes["s1"] != "log" {
		t.Fatalf("lanes %v", lanes)
	}
	for seq := 3; seq <= 2+maxAcks; seq++ {
		raw <- packet{Type: "read", Session: "s1", Seq: float64(seq), Log: true}
		<-out
	}
	raw <- packet{Type: "reply", Session: "s1", Seq: 2, Log: true}
	raw <- packet{Type: "reply", Session: "s1", Seq: float64(3 + maxAcks), Log: true}
	if p := <-out; int(p.Seq) != 3+maxAcks {
		t.Fatalf("ran an old packet again: %+v", p)
	}
}

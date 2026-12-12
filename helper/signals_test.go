package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func raisedSignals(t *testing.T, wow string) []string {
	t.Helper()
	entries, err := os.ReadDir(signalDir(wow))
	if err != nil {
		t.Fatal(err)
	}
	var raised []string
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.Size() > 0 && e.Name() != "valid.wav" {
			raised = append(raised, strings.TrimSuffix(e.Name(), ".wav"))
		}
	}
	return raised
}

// The addon loads a slot only when a signal file plays. So each change the player waits for must raise one file, the
// payload on disk must already name the file after it, and a running task's steps must not use up the slots.
func TestSignalsAnnounceWhatThePlayerWaitsFor(t *testing.T) {
	wow := t.TempDir()
	if _, err := install(wow); err != nil {
		t.Fatal(err)
	}
	start := func() *session {
		s := newSession(wow, map[string]string{}, func() {})
		s.writer = &payloadWriter{path: payloadPath(wow)}
		s.sig = openSignals(wow)
		return s
	}
	s := start()
	now := time.Unix(1790000000, 0)
	expect := func(what string, cursor payloadSignal, raised ...string) {
		t.Helper()
		p := readPayloadFile(t, s.writer.path)
		if p.Signal == nil || *p.Signal != cursor {
			t.Fatalf("%s: the payload names %+v, want %+v", what, p.Signal, cursor)
		}
		if got := raisedSignals(t, wow); !reflect.DeepEqual(got, raised) {
			t.Fatalf("%s: raised %v, want %v", what, got, raised)
		}
	}

	s.write(now)
	expect("the first payload", payloadSignal{Ready: 2, Progress: 1}, "ready-0001")
	s.ack(packet{Session: "s1", Seq: 7})
	s.write(now)
	expect("an ack", payloadSignal{Ready: 3, Progress: 1}, "ready-0001", "ready-0002")

	// What the app is short of changes with every frame of a packet. The addon reads it at the end of the packet's ack
	// window, so it is written and never signalled: a signal a frame would use up the files and the session's slots.
	for missing := 76; missing > 70; missing-- {
		s.setShort([][3]int{{17, 76, missing}})
		s.publish(now, true)
		s.write(now)
	}
	expect("a packet's frames arriving", payloadSignal{Ready: 3, Progress: 1}, "ready-0001", "ready-0002")
	if short := readPayloadFile(t, s.writer.path).Short; len(short) != 1 || short[0][2] != 71 {
		t.Fatalf("what the app is short of isn't in the payload: %v", short)
	}
	s.setShort(nil)

	s.upsert(cxThread{ID: "t1", Name: "Quest", UpdatedAt: 1, Status: cxStatus{Type: "idle"}})
	s.order = []string{"t1"}
	s.notify("thread/status/changed", json.RawMessage(`{"threadId":"t1","status":{"type":"active"}}`))
	s.publish(now, true)
	expect("a task that starts, published on its own event", payloadSignal{Ready: 4, Progress: 1}, "ready-0001", "ready-0002", "ready-0003")

	step := func(id, text string) {
		s.notify("item/completed", json.RawMessage(`{"threadId":"t1","turnId":"turn1","item":{"id":"`+id+`","type":"agentMessage","text":"`+text+`"}}`))
	}
	step("a1", "Reading the quest log")
	before := readPayloadFile(t, s.writer.path).Rev
	s.publish(now, true)
	if readPayloadFile(t, s.writer.path).Rev != before {
		t.Fatal("a running task's step rewrote the payload on its own event; it waits for the tick")
	}
	s.write(now)
	expect("a running task's first step, at the tick", payloadSignal{Ready: 4, Progress: 2}, "progress-0001", "ready-0001", "ready-0002", "ready-0003")

	step("a2", "Checking prices")
	s.write(now.Add(time.Second))
	expect("a step 1 s after the last progress signal", payloadSignal{Ready: 4, Progress: 2}, "progress-0001", "ready-0001", "ready-0002", "ready-0003")
	if turns := readPayloadFile(t, s.writer.path).Threads[0].Turns; len(turns) == 0 || turns[len(turns)-1].Text != "Checking prices" {
		t.Fatalf("the unsignalled step isn't in the payload: %+v", turns)
	}
	s.write(now.Add(progressEvery))
	expect("that step, once 5 s passed", payloadSignal{Ready: 4, Progress: 3}, "progress-0001", "progress-0002", "ready-0001", "ready-0002", "ready-0003")

	s.notify("turn/completed", json.RawMessage(`{"threadId":"t1","turn":{"id":"turn1","status":"completed"}}`))
	s.notify("thread/status/changed", json.RawMessage(`{"threadId":"t1","status":{"type":"idle"}}`))
	s.publish(now.Add(progressEvery), true)
	expect("a finished reply, published on its own event", payloadSignal{Ready: 5, Progress: 3}, "progress-0001", "progress-0002", "ready-0001", "ready-0002", "ready-0003", "ready-0004")

	// The app quits: the addon is signalled to load the offline payload, and that payload names the file the next app
	// raises first, so the addon sees it start.
	s.shutdown()
	expect("the offline payload", payloadSignal{Ready: 6, Progress: 3}, "progress-0001", "progress-0002", "ready-0001", "ready-0002", "ready-0003", "ready-0004", "ready-0005")
	if p := readPayloadFile(t, s.writer.path); p.Codex != "offline" {
		t.Fatalf("the app quit and the payload says %q", p.Codex)
	}

	// The client keeps a file that played, so an app that starts while WoW runs goes on after the files in use.
	s = start()
	s.write(now)
	expect("a restarted app's first payload", payloadSignal{Ready: 7, Progress: 3}, "progress-0001", "progress-0002", "ready-0001", "ready-0002", "ready-0003", "ready-0004", "ready-0005", "ready-0006")

	// With WoW closed, setup empties the files for the next client.
	if _, err := install(wow); err != nil {
		t.Fatal(err)
	}
	if installNeeded(wow) {
		t.Fatal("setup left something to install")
	}
	s = start()
	s.write(now)
	expect("the first payload after WoW closed", payloadSignal{Ready: 2, Progress: 1}, "ready-0001")
}

// A file the client holds open can't be replaced. Every such signal stays owed and goes out with a later publish: an
// addon that watches a file never raised waits for good.
func TestSignalsThatCouldNotBeWrittenAreRaisedLater(t *testing.T) {
	wow := t.TempDir()
	if _, err := installSignals(wow); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(payloadPath(wow)), 0o755); err != nil {
		t.Fatal(err)
	}
	s := newSession(wow, map[string]string{}, func() {})
	s.writer = &payloadWriter{path: payloadPath(wow)}
	s.sig = openSignals(wow)
	held := s.sig.dir
	s.sig.dir = filepath.Join(wow, "missing")
	now := time.Unix(1790000000, 0)
	s.write(now)
	s.ack(packet{Session: "s1", Seq: 7})
	s.write(now)
	if got := raisedSignals(t, wow); len(got) != 0 {
		t.Fatalf("raised %v into a folder it couldn't write", got)
	}
	s.sig.dir = held
	s.write(now.Add(time.Second))
	if got := raisedSignals(t, wow); !reflect.DeepEqual(got, []string{"ready-0001", "ready-0002"}) {
		t.Fatalf("the owed signals weren't both raised: %v", got)
	}
	if p := readPayloadFile(t, s.writer.path); p.Signal == nil || p.Signal.Ready != 3 {
		t.Fatalf("the payload names %+v, want the file after the owed ones", p.Signal)
	}
}

func TestInstallSignalsRemovesStaleFilesAboveLimit(t *testing.T) {
	wow := t.TempDir()
	if _, err := installSignals(wow); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(signalDir(wow), "ready-4096.wav")
	if err := os.WriteFile(stale, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	changed, err := installSignals(wow)
	if err != nil || changed != 1 {
		t.Fatalf("installSignals removed %d files, err=%v", changed, err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale signal file %s still exists", stale)
	}
}

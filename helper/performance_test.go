package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func BenchmarkWoWDetection(b *testing.B) {
	dir := b.TempDir()
	b.ReportAllocs()
	for b.Loop() {
		wowRunning(dir)
	}
}

func BenchmarkPayloadUnchanged(b *testing.B) {
	w := &payloadWriter{path: filepath.Join(b.TempDir(), "Payload.lua")}
	p := payload{V: protocolVersion, Codex: "ready"}
	for i := range maxThreads {
		p.Threads = append(p.Threads, bigThread(string(rune('a'+i)), maxTurnEntries, maxText))
	}
	now := time.Now()
	w.write(p, now)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		w.write(p, now)
	}
}

func BenchmarkInstallNeeded(b *testing.B) {
	wow := b.TempDir()
	if _, err := install(wow); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if installNeeded(wow) {
			b.Fatal("expected current install")
		}
	}
}

func BenchmarkLogTailIdle(b *testing.B) {
	path := filepath.Join(b.TempDir(), "Logs", "General.log")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("11/23 19:40:02.118  [N] Client started\r\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	tail := &logTail{path: path}
	tail.read()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		tail.read()
	}
}

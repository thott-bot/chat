package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// A signal file tells the addon that a new payload is on disk, so the addon loads a slot at once and loads none while
// nothing changed. PlaySoundFile reports whether a sound file plays: an empty file does not, and a file with sound
// does. The client reads a file again until it plays, then keeps it for as long as the client runs. So each file
// signals once, and the payload names the file the addon watches next.
const (
	signalFolder = "signal"
	signalCount  = 1024
	// One load every 5 s shows a running task's latest step. At that rate the 1024 slots of a UI session last 85
	// minutes of an agent at work.
	progressEvery = 5 * time.Second
)

// ready signals a change the player waits for. progress signals only a running task's latest step, which the addon
// loads only while its window is open.
var signalKinds = []string{"ready", "progress"}

// silentWAV is 10 ms of silence: 80 samples of 8-bit mono at 8 kHz.
var silentWAV = func() []byte {
	const rate, samples = 8000, 80
	b := make([]byte, 44, 44+samples)
	copy(b[0:], "RIFF")
	binary.LittleEndian.PutUint32(b[4:], 36+samples)
	copy(b[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)
	binary.LittleEndian.PutUint16(b[20:], 1)
	binary.LittleEndian.PutUint16(b[22:], 1)
	binary.LittleEndian.PutUint32(b[24:], rate)
	binary.LittleEndian.PutUint32(b[28:], rate)
	binary.LittleEndian.PutUint16(b[32:], 1)
	binary.LittleEndian.PutUint16(b[34:], 8)
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], samples)
	for range samples {
		b = append(b, 128)
	}
	return b
}()

func signalDir(wowDir string) string {
	return filepath.Join(addOnsDir(wowDir), payloadFolder, signalFolder)
}

func signalName(kind string, n int) string { return fmt.Sprintf("%s-%04d.wav", kind, n) }

func signalIndex(name string) (string, int) {
	kind, n := parseSignalAny(name)
	if n < 1 || n > signalCount || signalName(kind, n) != name {
		return "", 0
	}
	return kind, n
}

func parseSignalAny(name string) (string, int) {
	if !strings.HasSuffix(name, ".wav") {
		return "", 0
	}
	kind, digits, ok := strings.Cut(strings.TrimSuffix(name, ".wav"), "-")
	n, err := strconv.Atoi(digits)
	if !ok || err != nil || n < 1 || (kind != "ready" && kind != "progress") {
		return "", 0
	}
	return kind, n
}

func signalsCurrent(wowDir string) bool {
	entries, err := os.ReadDir(signalDir(wowDir))
	if err != nil {
		return false
	}
	found := map[string]bool{}
	for _, e := range entries {
		found[e.Name()] = true
	}
	if !found["empty.wav"] || !found["valid.wav"] {
		return false
	}
	for _, kind := range signalKinds {
		for n := 1; n <= signalCount; n++ {
			if !found[signalName(kind, n)] {
				return false
			}
		}
	}
	return true
}

// installSignals makes every signal file and empties the ones a past WoW run used. It runs only while WoW is closed:
// the client finds only files that exist when it starts.
func installSignals(wowDir string) (int, error) {
	dir := signalDir(wowDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	sizes := map[string]int64{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	changed := 0
	for _, e := range entries {
		name := e.Name()
		if kind, n := parseSignalAny(name); kind != "" && n > signalCount {
			if os.Remove(filepath.Join(dir, name)) == nil {
				changed++
			}
			continue
		}
		if info, err := e.Info(); err == nil {
			sizes[name] = info.Size()
		}
	}
	put := func(name string, data []byte) error {
		if size, ok := sizes[name]; ok && size == int64(len(data)) {
			return nil
		}
		changed++
		return os.WriteFile(filepath.Join(dir, name), data, 0o644)
	}
	if err := put("valid.wav", silentWAV); err != nil {
		return changed, err
	}
	if err := put("empty.wav", nil); err != nil {
		return changed, err
	}
	for _, kind := range signalKinds {
		for n := 1; n <= signalCount; n++ {
			if err := put(signalName(kind, n), nil); err != nil {
				return changed, err
			}
		}
	}
	return changed, nil
}

type signals struct {
	dir  string
	next map[string]int
	owed map[string]bool
}

// openSignals continues after the files a past app raised in this WoW run. A missing folder leaves no signals, and
// the addon then loads slots by the clock.
func openSignals(wowDir string) *signals {
	s := &signals{dir: signalDir(wowDir), next: map[string]int{}, owed: map[string]bool{}}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		for _, kind := range signalKinds {
			s.next[kind] = signalCount + 1
		}
		return s
	}
	for _, kind := range signalKinds {
		s.next[kind] = 1
	}
	for _, e := range entries {
		kind, n := signalIndex(e.Name())
		if info, err := e.Info(); n > 0 && err == nil && info.Size() > 0 && n >= s.next[kind] {
			s.next[kind] = n + 1
		}
	}
	return s
}

// cursor is the file the addon watches for kind, or 0 when every file is used.
func (s *signals) cursor(kind string) int {
	if s == nil || s.next[kind] == 0 || s.next[kind] > signalCount {
		return 0
	}
	return s.next[kind]
}

// raise uses the next file of kind. The payload that names the file after it must be on disk first.
func (s *signals) raise(kind string) {
	if s == nil {
		return
	}
	if n := s.cursor(kind); n > 0 {
		s.owed[signalName(kind, n)] = true
		s.next[kind] = n + 1
	}
}

// flush writes the raised files. A file the client holds open stays owed until a later flush.
func (s *signals) flush() {
	if s == nil {
		return
	}
	for name := range s.owed {
		if err := writeFileAtomic(filepath.Join(s.dir, name), silentWAV); err == nil {
			delete(s.owed, name)
		}
	}
}

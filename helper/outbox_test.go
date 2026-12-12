package main

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

// encodeFrames builds a packet's frames as Transport.lua does: its blocks as they are, then repair frames.
func encodeFrames(json string, tag byte, repairs int) [][frameBytes]byte {
	var z bytes.Buffer
	w := zlib.NewWriter(&z)
	w.Write([]byte(json))
	w.Close()
	stream := append([]byte{byte(z.Len() >> 8), byte(z.Len())}, z.Bytes()...)
	n := (len(stream) + blockBytes - 1) / blockBytes
	blocks := make([]block, n)
	for i := range blocks {
		copy(blocks[i][:], stream[i*blockBytes:])
	}
	frame := func(id int, data block) [frameBytes]byte {
		f := [frameBytes]byte{tag, byte(n >> 4), byte(n<<4) | byte(id>>8), byte(id)}
		copy(f[headerBytes:], data[:])
		return f
	}
	var frames [][frameBytes]byte
	for id, b := range blocks {
		frames = append(frames, frame(id, b))
	}
	for id := n; id < n+repairs; id++ {
		var sum block
		row := repairRow(id, n)
		for i := range blocks {
			if row[i/64]>>(i%64)&1 == 1 {
				xorBlock(&sum, &blocks[i])
			}
		}
		frames = append(frames, frame(id, sum))
	}
	return frames
}

func addOnsText(frame [frameBytes]byte) string {
	var b strings.Builder
	b.WriteString("Blizzard_Other: enabled\r\n")
	for n := 1; n <= bitCount; n++ {
		state := "disabled"
		if frame[(n-1)/8]&(0x80>>((n-1)%8)) != 0 {
			state = "enabled"
		}
		fmt.Fprintf(&b, "%s: %s\r\n", bitName(n), state)
	}
	b.WriteString("thott-bot-chat: enabled\r\n")
	return b.String()
}

const replyJSON = `{"type":"reply","session":"s1790000000","seq":7,"at":1790000000,"thread":"t1",` +
	`"text":"Where should I quest next? Anything worth buying with the three gold I have?",` +
	`"contextText":"WoW Forever 1.60.1.70009 · interface 16001\nCharacter: level 12 Night Elf Druid (race 4, class 11), Alliance"}`

func TestParseFrame(t *testing.T) {
	want := [frameBytes]byte{0x80, 0x01, 0xff, 0x00, 0x5a, frameBytes - 1: 0x3c}
	got, ok := parseFrame([]byte(addOnsText(want)))
	if !ok || got != want {
		t.Fatalf("got %x %v", got, ok)
	}
	partial := strings.Replace(addOnsText(want), "thott-bot-chat-bit-077: disabled\r\n", "", 1)
	if _, ok := parseFrame([]byte(partial)); ok {
		t.Fatal("accepted a file missing a bit")
	}
}

func decodeAll(d *frameDecoder, frames [][frameBytes]byte, now time.Time) []packet {
	var got []packet
	for _, f := range frames {
		if data, _, rebuilt := d.add(f, now); data != nil {
			p, err := decodePacket(data)
			if err != nil {
				panic(err)
			}
			p.Rebuilt = rebuilt
			got = append(got, p)
		}
	}
	return got
}

func longReply(seq int, context int) string {
	noise := make([]byte, context)
	random := rand.New(rand.NewPCG(uint64(seq), 1))
	for i := range noise {
		noise[i] = byte(random.Uint32())
	}
	return fmt.Sprintf(`{"type":"reply","session":"s1790000000","seq":%d,"at":1790000000,"thread":"t1","text":"hi","contextText":"%x"}`, seq, noise)
}

func TestFrameDecoderRebuildsLostFrames(t *testing.T) {
	now := time.Unix(1790000000, 0)
	frames := encodeFrames(replyJSON, 3, 0)
	if len(frames) < 4 {
		t.Fatalf("want a multi-frame packet, got %d frames", len(frames))
	}
	var twice [][frameBytes]byte
	for _, f := range frames {
		twice = append(twice, f, f)
	}
	var d frameDecoder
	if got := decodeAll(&d, twice, now); len(got) != 1 || got[0].Seq != 7 || got[0].Thread != "t1" || got[0].Rebuilt != 0 || !strings.HasPrefix(got[0].ContextText, "WoW Forever") {
		t.Fatalf("decoded %+v", got)
	}

	// Any loss: each frame the app misses costs one more repair frame, give or take, never the packet.
	random := rand.New(rand.NewPCG(7, 7))
	for _, size := range []int{0, 1500, 6000} {
		for _, loss := range []float64{0.03, 0.3, 0.7} {
			for run := range 20 {
				all := encodeFrames(longReply(run+1, size), byte(run), 4000)
				n := int(all[0][1])<<4 | int(all[0][2]>>4)
				var kept [][frameBytes]byte
				missed := 0
				for i, f := range all {
					if random.Float64() < loss {
						missed += min(1, max(0, n-i))
						continue
					}
					kept = append(kept, f)
				}
				var d frameDecoder
				got := decodeAll(&d, kept, now)
				if len(got) != 1 || got[0].Seq != float64(run+1) || got[0].Rebuilt != missed {
					t.Fatalf("%d bytes of context, %.0f%% lost, run %d: got %+v, %d blocks missed", size, loss*100, run, got, missed)
				}
			}
		}
	}

	// Packets in flight together, each with its own tag.
	a, b := encodeFrames(longReply(1, 500), 1, 30), encodeFrames(longReply(2, 500), 2, 30)
	var mixed [][frameBytes]byte
	for i := range max(len(a), len(b)) {
		if i < len(a) && i%3 != 0 {
			mixed = append(mixed, a[i])
		}
		if i < len(b) && i%4 != 0 {
			mixed = append(mixed, b[i])
		}
	}
	d = frameDecoder{}
	if got := decodeAll(&d, mixed, now); len(got) != 2 || got[0].Seq+got[1].Seq != 3 {
		t.Fatalf("interleaved packets: %+v", got)
	}

	// A tag's next packet after the last one's frames stopped, even one of the same size, is a new packet.
	d = frameDecoder{}
	first := encodeFrames(strings.Replace(replyJSON, `"seq":7`, `"seq":8`, 1), 5, 0)
	decodeAll(&d, first[:len(first)-1], now)
	if lost := d.expire(now.Add(packetIdle + time.Second)); len(lost) != 1 {
		t.Fatalf("an unfinished packet wasn't reported lost: %d", len(lost))
	}
	if got := decodeAll(&d, encodeFrames(strings.Replace(replyJSON, `"seq":7`, `"seq":9`, 1), 5, 0), now.Add(packetIdle+time.Second)); len(got) != 1 || got[0].Seq != 9 {
		t.Fatalf("packet after a stale one: %+v", got)
	}
}

func TestDecodePacketChecksNonsense(t *testing.T) {
	var d frameDecoder
	var data []byte
	for _, f := range encodeFrames(replyJSON, 0, 0) {
		if out, _, _ := d.add(f, time.Now()); out != nil {
			data = out
		}
	}
	data[len(data)-1] ^= 0xff
	if _, err := decodePacket(data); err == nil {
		t.Fatal("accepted a bad checksum")
	}
	for _, bad := range []string{`{"type":"hello","session":"s1"}`, `{"type":"hello","seq":1}`, `{"session":"s1","seq":1}`, `{"type":"x","session":"s1","seq":1.5}`, `{"type":"hello","session":"s1","seq":1e40}`, `{"type":"hello","session":"s1","seq":1,"at":-1}`} {
		var z bytes.Buffer
		w := zlib.NewWriter(&z)
		w.Write([]byte(bad))
		w.Close()
		if _, err := decodePacket(z.Bytes()); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestOutboxWatchesAddOnsFiles(t *testing.T) {
	dir := t.TempDir()
	account := filepath.Join(dir, "ACCOUNT")
	character := filepath.Join(account, "Realm", "Char")
	os.MkdirAll(character, 0o755)
	os.MkdirAll(filepath.Join(account, "SavedVariables"), 0o755)
	files := []string{filepath.Join(account, "AddOns.txt"), filepath.Join(character, "AddOns.txt")}

	o := newOutbox(dir)
	now := time.Unix(1790000000, 0)
	mtime := now
	save := func(text string, paths ...string) []packet {
		mtime = mtime.Add(40 * time.Millisecond)
		for _, p := range paths {
			os.WriteFile(p, []byte(text), 0o644)
			os.Chtimes(p, mtime, mtime)
			if f := o.files[p]; f != nil {
				f.pending = true
			}
		}
		if err := o.scan(now); err != nil {
			t.Fatal(err)
		}
		got := o.poll(now)
		if now = now.Add(settleFor - time.Millisecond); len(o.poll(now)) > 0 {
			t.Fatal("read a file before it settled")
		}
		now = now.Add(time.Millisecond)
		got = append(got, o.poll(now)...)
		now = now.Add(40 * time.Millisecond)
		return got
	}

	if got := save(addOnsText([frameBytes]byte{40}), files...); len(got) != 0 {
		t.Fatalf("starting state read as a packet: %+v", got)
	}
	frames := encodeFrames(replyJSON, 40, 0)
	var got []packet
	for i, f := range frames {
		text := addOnsText(f)
		if i == 1 {

			save(text[:len(text)/2], files...)
		}
		got = append(got, save(text, files...)...)
	}
	if len(got) != 1 || got[0].Seq != 7 || got[0].File != filepath.Join("ACCOUNT", "AddOns.txt") && got[0].File != filepath.Join("ACCOUNT", "Realm", "Char", "AddOns.txt") {
		t.Fatalf("got %+v", got)
	}

	if len(o.files) != 2 {
		t.Fatalf("watching %d files", len(o.files))
	}
}

// testdata/frames.txt holds a packet's JSON, then its frames as Transport.lua made them (its blocks, then repair
// frames), one hex frame a line, then "# top-up" and the repair frames it sent more for a payload 2 blocks short. The
// app rebuilds the packet with blocks missing from either round only if the Lua rows match the app's.
func TestRealEncoderFrames(t *testing.T) {
	text, err := os.ReadFile(filepath.Join("testdata", "frames.txt"))
	if err != nil {
		t.Fatal(err)
	}
	head, rest, _ := strings.Cut(string(text), "\n")
	firstRound, topUp, cut := strings.Cut(rest, "# top-up")
	var want packet
	if !cut || json.Unmarshal([]byte(strings.TrimPrefix(head, "# ")), &want) != nil {
		t.Fatal("want the packet's JSON, its frames, then # top-up and its frames")
	}
	frames := func(lines string) [][frameBytes]byte {
		var out [][frameBytes]byte
		for _, line := range strings.Fields(lines) {
			raw, err := hex.DecodeString(line)
			if err != nil || len(raw) != frameBytes {
				t.Fatalf("bad frame line %q", line)
			}
			frame, ok := parseFrame([]byte(addOnsText([frameBytes]byte(raw))))
			if !ok {
				t.Fatal("frame did not survive AddOns.txt")
			}
			out = append(out, frame)
		}
		return out
	}
	first := frames(firstRound)
	n := int(first[0][1])<<4 | int(first[0][2]>>4)
	// The first and last blocks are missed; the repair frames of either round rebuild them.
	for name, repairs := range map[string][][frameBytes]byte{"first round": first[n:], "top-up": frames(topUp)} {
		var d frameDecoder
		got := decodeAll(&d, slices.Concat(first[1:n-1], repairs), time.Now())
		if len(got) != 1 || got[0].Rebuilt != 2 {
			t.Fatalf("the %s's repair frames didn't rebuild the first and last blocks: %+v", name, got)
		}
		if got[0].Rebuilt = 0; !reflect.DeepEqual(got[0], want) {
			t.Fatalf("the %s rebuilt %+v, want %+v", name, got[0], want)
		}
	}
}

// A lost notification loses only the frame it was for: the repair frames that follow rebuild it.
func TestOutboxRecoversAMissedNotification(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AddOns.txt")
	now := time.Unix(1790000000, 0)
	o := newOutbox(dir)
	os.WriteFile(path, []byte(addOnsText([frameBytes]byte{})), 0o600)
	if err := o.scan(now); err != nil {
		t.Fatal(err)
	}
	o.poll(now)
	o.poll(now.Add(settleFor))
	frames := encodeFrames(replyJSON, 0, 20)
	missed := len(frames) - 21
	var got []packet
	for i, frame := range frames {
		now = now.Add(40 * time.Millisecond)
		if err := os.WriteFile(path, []byte(addOnsText(frame)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now, now); err != nil {
			t.Fatal(err)
		}
		if i != missed {
			o.files[path].pending = true
		}
		got = append(got, o.poll(now)...)
		if got = append(got, o.poll(now.Add(settleFor))...); i <= missed && len(got) != 0 {
			t.Fatal("read a packet with a block missing")
		}
	}
	if len(got) != 1 || got[0].Seq != 7 || got[0].Rebuilt != 1 {
		t.Fatalf("the repair frames didn't rebuild the missed block: %+v", got)
	}
}

func TestOutboxRescansAfterAnOverflow(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	errs, done, watched := make(chan error), make(chan error, 1), make(chan string, 16)
	o := newOutbox(dir)
	o.watchDir = func(path string) error { watched <- path; return nil }
	// With no events channel, the new folder is found only by the rescan that an overflow starts.
	go func() { done <- o.watch(ctx, nil, errs, make(chan packet)) }()
	overflow := func() {
		select {
		case errs <- fsnotify.ErrEventOverflow:
		case err := <-done:
			t.Fatalf("watcher stopped: %v", err)
		}
	}
	overflow()
	added := filepath.Join(dir, "Character")
	if err := os.Mkdir(added, 0o700); err != nil {
		t.Fatal(err)
	}
	overflow()
	for {
		select {
		case path := <-watched:
			if path == added {
				return
			}
		case err := <-done:
			t.Fatalf("watcher stopped: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("the overflow didn't rescan")
		}
	}
}

func TestFilesystemNotificationsDeliverFramesAndCancel(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		atomic, create, reset, gap bool
	}{
		{name: "in-place"},
		{name: "rename", atomic: true},
		{name: "replace-with-gap", gap: true},
		{name: "new-character", atomic: true, create: true},
		{name: "recreated-folder", reset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "Account")
			os.MkdirAll(dir, 0o700)
			path := filepath.Join(dir, "AddOns.txt")
			os.WriteFile(path, []byte(addOnsText([frameBytes]byte{})), 0o600)
			s := newSession("", map[string]string{}, func() {})
			s.writer = &payloadWriter{path: filepath.Join(root, "Payload.lua")}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			raw, out := make(chan packet, 1), make(chan packet, 1)
			go func() { done <- watchOutbox(ctx, dir, raw, nil) }()
			go s.deliver(ctx, raw, out)
			t.Cleanup(cancel)
			time.Sleep(10 * settleFor)
			if tc.reset {
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
			}
			if tc.create {
				path = filepath.Join(dir, "Realm", "Character", "AddOns.txt")
			}
			if tc.create || tc.reset {
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(addOnsText([frameBytes]byte{})), 0o600); err != nil {
					t.Fatal(err)
				}
				time.Sleep(10 * settleFor)
			}
			at := strings.Replace(replyJSON, "1790000000,", fmt.Sprint(time.Now().Unix(), ","), 1)
			for _, frame := range encodeFrames(at, 0, 0) {
				data := []byte(addOnsText(frame))
				var err error
				if tc.gap {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					time.Sleep(3 * settleFor)
				}
				if tc.atomic {
					err = writeFileAtomic(path, data)
				} else {
					err = os.WriteFile(path, data, 0o600)
				}
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(40 * time.Millisecond)
			}
			select {
			case p := <-out:
				if p.Type != "reply" || p.Seq != 7 || p.Thread != "t1" {
					t.Fatalf("wrong packet: %+v", p)
				}
				if got := readPayloadFile(t, s.writer.path); !slices.Contains(got.Acks[p.Session], 7) {
					t.Fatalf("packet wasn't acknowledged: %+v", got.Acks)
				}
			case err := <-done:
				t.Fatalf("watcher stopped: %v", err)
			case <-time.After(3 * time.Second):
				t.Fatal("filesystem notifications lost the packet")
			}
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("watcher did not stop")
			}
		})
	}
}

// On a first run, AddOns.txt has no bit lines yet, or WoW writes it only after the app starts. The app takes the first
// frame it reads from a file as an old one, so the addon's first packet, its hello, arrives through its repair frames.
func TestOutboxReadsTheFirstPacketOfAFirstRun(t *testing.T) {
	dir := t.TempDir()
	before := filepath.Join(dir, "ACCOUNT", "AddOns.txt")
	after := filepath.Join(dir, "OTHER", "AddOns.txt")
	o := newOutbox(dir)
	now := time.Unix(1790000000, 0)
	read := func(path string, text string) []packet {
		os.MkdirAll(filepath.Dir(path), 0o755)
		os.WriteFile(path, []byte(text), 0o644)
		mtime := now.Add(-time.Second)
		os.Chtimes(path, mtime, mtime)
		if err := o.scan(now); err != nil {
			t.Fatal(err)
		}
		if f := o.files[path]; f != nil {
			f.pending = true
		}
		o.poll(now)
		now = now.Add(settleFor)
		got := o.poll(now)
		now = now.Add(40 * time.Millisecond)
		return got
	}
	if got := read(before, "Blizzard_Other: enabled\r\n"); len(got) != 0 {
		t.Fatalf("a file without bit lines read as a packet: %+v", got)
	}
	for i, path := range []string{before, after} {
		seq := i + 1
		var got []packet
		for _, f := range encodeFrames(strings.Replace(replyJSON, `"seq":7`, fmt.Sprintf(`"seq":%d`, seq), 1), 90, 12) {
			got = append(got, read(path, addOnsText(f))...)
		}
		if len(got) != 1 || got[0].Seq != float64(seq) || got[0].Rebuilt != 1 {
			t.Fatalf("%s: the first packet was not read: %+v", path, got)
		}
	}
}

// The app tells the addon which packets it is still short of, and by how many blocks, so the addon can top them up.
func TestOutboxReportsWhatItIsShortOf(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AddOns.txt")
	now := time.Unix(1790000000, 0)
	o := newOutbox(dir)
	var reports [][][3]int
	o.onShort = func(short [][3]int) { reports = append(reports, short) }
	write := func(frame [frameBytes]byte) []packet {
		now = now.Add(40 * time.Millisecond)
		os.WriteFile(path, []byte(addOnsText(frame)), 0o600)
		os.Chtimes(path, now, now)
		if err := o.scan(now); err != nil {
			t.Fatal(err)
		}
		got := append(o.poll(now), o.poll(now.Add(settleFor))...)
		o.reportShort(now)
		return got
	}
	write([frameBytes]byte{})
	frames := encodeFrames(longReply(1, 300), 9, 20)
	n := int(frames[0][1])<<4 | int(frames[0][2]>>4)
	for _, f := range frames[:n-2] {
		write(f)
	}
	if last := reports[len(reports)-1]; len(last) != 1 || last[0] != [3]int{9, n, 2} {
		t.Fatalf("want 2 blocks short of tag 9, got %v", last)
	}
	var got []packet
	for _, f := range frames[n:] {
		got = append(got, write(f)...)
	}
	if len(got) != 1 || got[0].Rebuilt != 2 || len(reports[len(reports)-1]) != 0 {
		t.Fatalf("the top-up didn't finish the packet and clear the report: %+v %v", got, reports[len(reports)-1])
	}

	// Rescans of the idle file re-read its last frame: no new packet starts and nothing reads as short or lost.
	for range 3 {
		now = now.Add(rescanEvery)
		if err := o.scan(now); err != nil {
			t.Fatal(err)
		}
		o.poll(now)
		o.poll(now.Add(settleFor))
		o.reportShort(now)
		if packets := len(o.accounts["AddOns.txt"].packets); packets != 0 || len(o.shortfall) != 0 {
			t.Fatalf("a re-read started %d packets, short %v", packets, o.shortfall)
		}
	}
}

// One save writes the same frame to each character's AddOns.txt, so a frame the app misses in one file it can read
// in another, and it needs no repair frame for it.
func TestOutboxReadsAFrameFromAnyFile(t *testing.T) {
	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "ACCOUNT", "AddOns.txt"), filepath.Join(dir, "ACCOUNT", "Realm", "Char", "AddOns.txt")}
	now := time.Unix(1790000000, 0)
	o := newOutbox(dir)
	write := func(path string, frame [frameBytes]byte) []packet {
		now = now.Add(40 * time.Millisecond)
		os.MkdirAll(filepath.Dir(path), 0o755)
		os.WriteFile(path, []byte(addOnsText(frame)), 0o600)
		os.Chtimes(path, now, now)
		if err := o.scan(now); err != nil {
			t.Fatal(err)
		}
		return append(o.poll(now), o.poll(now.Add(settleFor))...)
	}
	for _, path := range paths {
		write(path, [frameBytes]byte{})
	}
	var got []packet
	for i, f := range encodeFrames(longReply(1, 300), 9, 0) {
		got = append(got, write(paths[i%2], f)...)
	}
	if len(got) != 1 || got[0].Rebuilt != 0 {
		t.Fatalf("frames split across two files didn't rebuild the packet as they are: %+v", got)
	}
}

// After a Reload UI, a new packet can reuse a finished one's tag and size; its frames don't fit the finished packet.
func TestFrameDecoderTellsANewPacketWithAFinishedOnesTag(t *testing.T) {
	now := time.Unix(1790000000, 0)
	first := encodeFrames(strings.Replace(replyJSON, `"seq":7`, `"seq":1`, 1), 4, 3)
	second := encodeFrames(strings.Replace(replyJSON, `"s1790000000","seq":7`, `"s1790000999","seq":1`, 1), 4, 3)
	if first[0][1] != second[0][1] || first[0][2]>>4 != second[0][2]>>4 {
		t.Fatal("test setup: the two packets should have the same block count")
	}
	var d frameDecoder
	got := decodeAll(&d, first, now)
	got = append(got, decodeAll(&d, second, now.Add(time.Second))...)
	if len(got) != 2 || got[1].Session != "s1790000999" {
		t.Fatalf("the second packet was swallowed: %+v", got)
	}
}

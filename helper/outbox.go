package main

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
)

const (
	settleFor      = 8 * time.Millisecond
	rescanEvery    = 30 * time.Second
	frameBytes     = bitCount / 8
	maxPacketBytes = 1 << 20
)

type packet struct {
	Type    string `json:"type"`
	Session string `json:"session"`

	Seq         float64 `json:"seq"`
	At          float64 `json:"at"`
	Addon       string  `json:"addon"`
	Text        string  `json:"text"`
	Cwd         string  `json:"cwd"`
	Model       string  `json:"model"`
	Effort      string  `json:"effort"`
	Thread      string  `json:"thread"`
	Title       string  `json:"title"`
	Approval    string  `json:"approval"`
	Always      bool    `json:"always,omitempty"`
	Choice      string  `json:"choice,omitempty"`
	ContextText string  `json:"contextText"`
	Plain       bool    `json:"plain"`
	// M is what the addon measured in this UI session. The app only logs it.
	M *measured `json:"m"`

	File    string `json:"-"`
	Rebuilt int    `json:"-"`
	// Log marks a packet read from the client's log, not from AddOns.txt frames.
	Log bool `json:"-"`
}

type measured struct {
	Signals string  `json:"signals"` // "on", or why the addon loads slots by the clock
	Slots   int     `json:"slots"`   // loads left in this UI session
	Poll    float64 `json:"poll"`    // microseconds, the mean cost of one look at the signal files
	Save    float64 `json:"save"`    // microseconds, the mean cost of one frame saved to AddOns.txt
	Log     float64 `json:"log"`     // microseconds, the cost of the last packet written to the client's log
}

func (m *measured) String() string {
	if m == nil {
		return ""
	}
	return fmt.Sprintf("; addon: signals %s, %d slots left, signal check %.0f µs, frame save %.0f µs, log write %.0f µs", m.Signals, m.Slots, m.Poll, m.Save, m.Log)
}

type outbox struct {
	dir        string
	files      map[string]*addonList
	dirs       map[string]bool
	accounts   map[string]*frameDecoder
	shortfall  [][3]int
	onShort    func([][3]int)
	watchDir   func(string) error
	unwatchDir func(string) error
}

type addonList struct {
	mod     time.Time
	size    int64
	changed time.Time
	pending bool
	based   bool
	last    [frameBytes]byte
}

func newOutbox(dir string) *outbox {
	return &outbox{dir: dir, files: map[string]*addonList{}, dirs: map[string]bool{}, accounts: map[string]*frameDecoder{}}
}

// watchOutbox sends each packet it reads to out, and the packets it is still short of to onShort when they change.
func watchOutbox(ctx context.Context, dir string, out chan<- packet, onShort func([][3]int)) error {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer w.Close()
	o := newOutbox(dir)
	o.onShort = onShort
	o.watchDir = w.Add
	o.unwatchDir = w.Remove
	return o.watch(ctx, w.Events, w.Errors, out)
}

func (o *outbox) watch(ctx context.Context, events <-chan fsnotify.Event, errs <-chan error, out chan<- packet) error {
	if err := o.scan(time.Now()); err != nil {
		return err
	}
	tick := time.NewTicker(rescanEvery)
	defer tick.Stop()
	settle := time.NewTimer(settleFor)
	defer settle.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err, ok := <-errs:
			if !ok {
				return errors.New("filesystem notifications stopped")
			}
			// An overflow means the system dropped notifications because its queue was full. A rescan reads every
			// AddOns.txt again.
			if !errors.Is(err, fsnotify.ErrEventOverflow) {
				return err
			}
			if err := o.scan(time.Now()); err != nil {
				return err
			}
		case event, ok := <-events:
			if !ok {
				return errors.New("filesystem notifications stopped")
			}
			if !event.Has(fsnotify.Create | fsnotify.Write | fsnotify.Remove | fsnotify.Rename) {
				continue
			}
			if strings.EqualFold(filepath.Base(event.Name), "AddOns.txt") {
				if f := o.files[event.Name]; f != nil {
					f.pending = true
				} else if err := o.scan(time.Now()); err != nil {
					return err
				}
			} else {
				changedDir := o.dirs[event.Name]
				if changedDir && event.Has(fsnotify.Remove|fsnotify.Rename) {
					o.unwatchDir(event.Name)
					delete(o.dirs, event.Name)
				}
				if event.Has(fsnotify.Create) {
					info, err := os.Stat(event.Name)
					changedDir = err == nil && info.IsDir()
				}
				if !changedDir {
					continue
				}
				if err := o.scan(time.Now()); err != nil {
					return err
				}
			}
		case now := <-tick.C:
			if err := o.scan(now); err != nil {
				return err
			}
		case <-settle.C:
		}
		now := time.Now()
		for _, p := range o.poll(now) {
			select {
			case out <- p:
			case <-ctx.Done():
				return nil
			}
		}
		o.reportShort(now)
		for _, f := range o.files {
			if f.pending {
				settle.Reset(settleFor)
				break
			}
		}
	}
}

func (o *outbox) poll(now time.Time) []packet {
	var out []packet
	for path, f := range o.files {
		if !f.pending {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				f.pending = false
			}
			continue
		}
		if !info.ModTime().Equal(f.mod) || info.Size() != f.size {
			f.mod, f.size, f.changed, f.pending = info.ModTime(), info.Size(), now, true
			continue
		}
		if f.pending && now.Sub(f.changed) >= settleFor {
			f.pending = false
			if p, ok := o.read(path, f, now); ok {
				out = append(out, p)
			}
		}
	}
	return out
}

func (o *outbox) scan(now time.Time) error {
	found := map[string]bool{}
	dirs := map[string]bool{}
	watch := func(path string) error {
		dirs[path] = true
		if o.watchDir != nil && !o.dirs[path] {
			if err := o.watchDir(path); err != nil {
				return err
			}
			o.dirs[path] = true
		}
		return nil
	}
	if err := watch(filepath.Dir(o.dir)); err != nil {
		return err
	}
	err := filepath.WalkDir(o.dir, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		case d.IsDir() && strings.EqualFold(d.Name(), "SavedVariables"):
			return filepath.SkipDir
		case d.IsDir():
			return watch(path)
		case d.Type().IsRegular() && strings.EqualFold(d.Name(), "AddOns.txt"):
			found[path] = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	for path := range o.dirs {
		if !dirs[path] {
			if o.unwatchDir != nil {
				o.unwatchDir(path)
			}
			delete(o.dirs, path)
		}
	}
	for path := range found {
		if o.files[path] == nil {
			o.files[path] = &addonList{}
		}
		// Recheck known files too, because a filesystem notification can be lost.
		o.files[path].pending = true
	}
	for path := range o.files {
		if !found[path] {
			// A save can remove the file for a short time. Keep its partial packet until the character folder is
			// gone.
			if info, err := os.Stat(filepath.Dir(path)); err != nil || !info.IsDir() {
				delete(o.files, path)
			}
		}
	}
	for _, d := range o.accounts {
		logLost(d.expire(now))
	}
	return nil
}

func (o *outbox) read(path string, f *addonList, now time.Time) (packet, bool) {
	file, err := openShared(path)
	if err != nil {
		return packet{}, false
	}
	defer file.Close()
	text, err := io.ReadAll(io.LimitReader(file, maxPacketBytes+1))
	if err != nil || len(text) > maxPacketBytes {
		return packet{}, false
	}
	frame, ok := parseFrame(text)
	if !ok {
		return packet{}, false
	}
	// The frame on disk when the app first reads a file is an old one. A frame read twice is a rescan's re-read.
	if !f.based || frame == f.last {
		f.based, f.last = true, frame
		return packet{}, false
	}
	f.last = frame
	d := o.account(path)
	data, tag, rebuilt := d.add(frame, now)
	logLost(d.expire(now))
	if data == nil {
		return packet{}, false
	}
	name, _ := filepath.Rel(o.dir, path)
	p, err := decodePacket(data)
	if err != nil {
		// Frames of two packets that share a tag rebuild nonsense. Start the tag again from its next frames.
		delete(d.packets, tag)
		logf("Dropped a packet from %s: %v", name, err)
		return packet{}, false
	}
	p.File, p.Rebuilt = name, rebuilt
	return p, true
}

// account returns the decoder of the WoW account folder that holds path. One save writes the same frame to the
// account's AddOns.txt and to each of its characters', so a frame missed in one file can come from another.
func (o *outbox) account(path string) *frameDecoder {
	rel, _ := filepath.Rel(o.dir, path)
	name, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	if o.accounts[name] == nil {
		o.accounts[name] = &frameDecoder{}
	}
	return o.accounts[name]
}

func logLost(lost []*fountain) {
	for _, f := range lost {
		logf("Lost a packet: %d of its %d blocks known when its frames stopped", f.rank, f.n)
	}
}

// reportShort tells onShort, when it changes, each packet still being rebuilt: its tag, block count and the blocks it
// lacks. The addon sends that many repair frames more.
func (o *outbox) reportShort(now time.Time) {
	if o.onShort == nil {
		return
	}
	var short [][3]int
	for _, d := range o.accounts {
		for tag, f := range d.packets {
			if !f.done && now.Sub(f.last) <= packetIdle {
				short = append(short, [3]int{int(tag), f.n, f.n - f.rank})
			}
		}
	}
	slices.SortFunc(short, func(a, b [3]int) int { return a[0] - b[0] })
	if !slices.Equal(short, o.shortfall) {
		o.shortfall = short
		o.onShort(short)
	}
}

func parseFrame(text []byte) ([frameBytes]byte, bool) {
	var frame [frameBytes]byte
	var seen [bitCount]bool
	count := 0
	for line := range strings.SplitSeq(string(text), "\n") {
		name, state, ok := strings.Cut(strings.TrimSpace(line), ":")
		digits, isBit := strings.CutPrefix(name, "thott-bot-chat-bit-")
		n, err := strconv.Atoi(digits)
		if !ok || !isBit || len(digits) != 3 || err != nil || n < 1 || n > bitCount {
			continue
		}
		switch strings.TrimSpace(state) {
		case "enabled":
			frame[(n-1)/8] |= 0x80 >> ((n - 1) % 8)
		case "disabled":
		default:
			continue
		}
		if !seen[n-1] {
			seen[n-1] = true
			count++
		}
	}
	return frame, count == bitCount
}

type frameDecoder struct {
	packets map[byte]*fountain
	lost    []*fountain
}

// add returns a packet's data once its frames rebuild it, its tag, and how many of its blocks came from repair frames.
func (d *frameDecoder) add(frame [frameBytes]byte, now time.Time) ([]byte, byte, int) {
	tag, n, id := frame[0], int(frame[1])<<4|int(frame[2]>>4), int(frame[2]&0x0f)<<8|int(frame[3])
	if n == 0 {
		return nil, tag, 0
	}
	if d.packets == nil {
		d.packets = map[byte]*fountain{}
	}
	f := d.packets[tag]
	if f == nil || f.n != n || now.Sub(f.last) > packetIdle || f.done && !f.belongs(id, block(frame[headerBytes:])) {
		if f != nil && !f.done {
			d.lost = append(d.lost, f)
		}
		f = newFountain(n)
		f.tag = tag
		d.packets[tag] = f
	}
	f.last = now
	stream := f.add(id, block(frame[headerBytes:]))
	if stream == nil {
		return nil, tag, 0
	}
	size := int(binary.BigEndian.Uint16(stream))
	if 2+size > len(stream) || 2+size <= len(stream)-blockBytes {
		return []byte{}, tag, 0
	}
	return stream[2 : 2+size], tag, f.n - f.direct
}

// expire forgets packets whose frames stopped and returns those it never rebuilt.
func (d *frameDecoder) expire(now time.Time) []*fountain {
	for tag, f := range d.packets {
		if now.Sub(f.last) > packetIdle {
			if !f.done {
				d.lost = append(d.lost, f)
			}
			delete(d.packets, tag)
		}
	}
	lost := d.lost
	d.lost = nil
	return lost
}

func decodePacket(data []byte) (packet, error) {
	r, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return packet{}, err
	}
	defer r.Close()
	body, err := io.ReadAll(io.LimitReader(r, maxPacketBytes+1))
	if err != nil {
		return packet{}, err
	}
	if len(body) > maxPacketBytes {
		return packet{}, errors.New("packet too large")
	}
	var p packet
	if err := json.Unmarshal(body, &p); err != nil {
		return packet{}, err
	}
	if p.Type == "" || p.Session == "" || p.Seq < 1 || p.Seq >= math.MaxInt64 || p.Seq != math.Trunc(p.Seq) || p.At < 0 || p.At >= math.MaxInt64 || p.At != math.Trunc(p.At) {
		return packet{}, errors.New("packet has an invalid type, session, seq or timestamp")
	}
	return p, nil
}

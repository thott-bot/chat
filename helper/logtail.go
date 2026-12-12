package main

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base32"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// The addon writes chat packets under TBC1_ and private character sync snapshots under TBCS1_ to the client's log
// with C_Log.LogMessage, followed by padding lines that flush WoW's log buffer to Logs/General.log.
const (
	logMark  = "TBC1_"
	syncMark = "TBCS1_"
	// A write to a file the client keeps open does not always raise a notification, so the app polls. Ten reads a
	// second add at most 0.1 s to a send.
	logPoll       = 100 * time.Millisecond
	logHeadBytes  = 64
	logLineLimit  = 8192
	logPartsLimit = (2 + 65535 + 4 + 599) / 600
	logOpenLimit  = 8
)

var logEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

func logPath(wowDir string) string { return filepath.Join(wowDir, "Logs", "General.log") }

type logPacket struct {
	parts [][]byte
	have  int
}

type logTail struct {
	path     string
	onSync   func([]byte)
	placed   bool
	offset   int64
	lastMod  time.Time
	lastOpen time.Time
	head     []byte
	carry    []byte
	skip     bool
	open     map[string]*logPacket
	order    []string
	buf      []byte
}

// watchLog sends each chat packet the addon wrote to the client's log to out, and forwards sync snapshots to onSync.
func watchLog(ctx context.Context, path string, out chan<- packet, onSync func([]byte)) {
	t := &logTail{path: path, onSync: onSync}
	tick := time.NewTicker(logPoll)
	defer tick.Stop()
	for {
		for _, p := range t.read() {
			if out == nil {
				continue
			}
			select {
			case out <- p:
			case <-ctx.Done():
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// read returns the packets in the lines added since the last read. Its first read of a file that already exists
// starts at the end: older lines are packets of a past app.
func (t *logTail) read() []packet {
	if t.placed {
		info, err := os.Stat(t.path)
		if err != nil {
			t.restart()
			return nil
		}
		if info.Size() == t.offset && info.ModTime().Equal(t.lastMod) && time.Since(t.lastOpen) < time.Second {
			return nil
		}
	}
	f, err := openShared(t.path)
	if err != nil {
		// The next file is a new client run. Read it from its start.
		t.restart()
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil
	}
	t.lastMod, t.lastOpen = info.ModTime(), time.Now()
	head := make([]byte, logHeadBytes)
	n, _ := f.ReadAt(head, 0)
	head = head[:n]
	if i := bytes.IndexByte(head, 0); i >= 0 {
		head = head[:i]
	}
	switch {
	case !t.placed:
		t.placed, t.offset = true, info.Size()
	case info.Size() < t.offset || !bytes.HasPrefix(head, t.head):
		// The client empties the file when it starts.
		t.restart()
	}
	t.head = head
	var out []packet
	if t.buf == nil {
		t.buf = make([]byte, 256<<10)
	}
	for {
		n, err := f.ReadAt(t.buf, t.offset)
		chunk := t.buf[:n]
		// A client that starts while the last one still writes leaves a gap of zero bytes. Wait there for its lines.
		if i := bytes.IndexByte(chunk, 0); i >= 0 {
			chunk, err = chunk[:i], io.EOF
		}
		t.offset += int64(len(chunk))
		out = append(out, t.lines(chunk)...)
		if err != nil || n == 0 {
			return out
		}
	}
}

func (t *logTail) restart() {
	*t = logTail{path: t.path, onSync: t.onSync, placed: true, buf: t.buf}
}

func (t *logTail) lines(chunk []byte) []packet {
	var out []packet
	for len(chunk) > 0 {
		end := bytes.IndexByte(chunk, '\n')
		if end < 0 {
			if t.skip || len(t.carry)+len(chunk) > logLineLimit {
				t.carry, t.skip = nil, true
			} else {
				t.carry = append(t.carry, chunk...)
			}
			break
		}
		line := chunk[:end]
		chunk = chunk[end+1:]
		if t.skip {
			t.skip = false
			continue
		}
		if len(t.carry) > 0 {
			line = append(t.carry, line...)
			t.carry = nil
		}
		if p, ok := t.line(line); ok {
			out = append(out, p)
		}
	}
	return out
}

func (t *logTail) line(line []byte) (packet, bool) {
	if len(line) > logLineLimit {
		return packet{}, false
	}
	mark := logMark
	isSync := false
	at := bytes.Index(line, []byte(logMark))
	if at < 0 {
		at = bytes.Index(line, []byte(syncMark))
		if at < 0 {
			return packet{}, false
		}
		mark = syncMark
		isSync = true
	}
	fields := bytes.Split(bytes.TrimRight(line[at+len(mark):], "\r"), []byte("_"))
	if len(fields) != 5 {
		return packet{}, false
	}
	var numbers [4]int64
	for i := range numbers {
		n, err := strconv.ParseInt(string(fields[i]), 10, 64)
		if err != nil || n < 1 {
			return packet{}, false
		}
		numbers[i] = n
	}
	session, seq, part, parts := numbers[0], numbers[1], int(numbers[2]), int(numbers[3])
	data, err := logEncoding.DecodeString(string(fields[4]))
	if err != nil || parts > logPartsLimit || part > parts {
		return packet{}, false
	}
	key := mark + string(fields[0]) + "_" + string(fields[1])
	if t.open == nil {
		t.open = map[string]*logPacket{}
	}
	p := t.open[key]
	if p == nil || len(p.parts) != parts {
		if p == nil {
			t.order = append(t.order, key)
		}
		p = &logPacket{parts: make([][]byte, parts)}
		t.open[key] = p
		for len(t.order) > logOpenLimit {
			delete(t.open, t.order[0])
			t.order = t.order[1:]
		}
	}
	if p.parts[part-1] == nil {
		p.have++
	}
	p.parts[part-1] = data
	if p.have < parts {
		return packet{}, false
	}
	t.forget(key)
	stream := bytes.Join(p.parts, nil)
	if len(stream) < 2 {
		return packet{}, false
	}
	size := int(binary.BigEndian.Uint16(stream))
	if 2+size > len(stream) {
		return packet{}, false
	}
	compressed := stream[2 : 2+size]
	if isSync {
		if t.onSync != nil {
			if raw, err := inflateZlib(compressed); err == nil {
				t.onSync(raw)
			}
		}
		return packet{}, false
	}
	got, err := decodePacket(compressed)
	if err != nil || got.Session != "s"+strconv.FormatInt(session, 10) || int64(got.Seq) != seq {
		logf("Dropped a packet from the client's log: it doesn't decode to the packet its lines name")
		return packet{}, false
	}
	got.File, got.Log = filepath.Base(t.path), true
	return got, true
}

func inflateZlib(data []byte) ([]byte, error) {
	r, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(io.LimitReader(r, 1<<20))
}

func (t *logTail) forget(key string) {
	delete(t.open, key)
	for i, k := range t.order {
		if k == key {
			t.order = append(t.order[:i], t.order[i+1:]...)
			break
		}
	}
}

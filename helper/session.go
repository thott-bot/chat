package main

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	offlineNote      = "The thott.bot app isn't running."
	restartNote      = "Restart WoW to finish setup."
	claudeSignInNote = "Sign in to the Claude Code CLI on this computer."
)

var codexNotes = map[string]string{
	"missing":    "Install the Codex CLI, the Claude Code CLI or another supported CLI.",
	"signed-out": "Sign in to the Codex CLI on this computer.",
	"error":      "Codex isn't running. The thott.bot app is starting it.",
}

type session struct {
	ctx       context.Context
	wowDir    string
	onTick    func()
	onSync    func([]byte)
	syncedAt  func() int64
	origins   map[string]string
	findAgent func(name string) string

	mu              sync.Mutex
	codex           string
	models          []payloadModel
	threads         map[string]*threadState
	order           []string
	approvals       []*approval
	failed          []payloadThread
	acks            map[string][]int64
	logSeen         map[string]bool
	short           [][3]int
	hello           time.Time
	codexErr        string
	writeErr        string
	watchErr        string
	listWanted      bool
	accountWanted   bool
	mcpWanted       map[string]bool
	serverNames     map[string]string
	claude          map[string]*claudeThread
	claudePath      string
	claudeModels    []payloadModel
	claudeInstalled bool
	claudeConfig    string
	claudeFile      string
	claudeChecked   bool
	claudeRecheck   bool
	acp             map[string]*acpThread
	acpPaths        map[string]string
	acpFile         string
	acpChecked      bool
	listed          bool
	dirty           bool
	shortDirty      bool
	closed          bool

	// wake asks the run loop to publish an urgent change now, not at its next tick.
	wake chan struct{}

	// writeMu guards the writer and the signal state.
	writeMu      sync.Mutex
	writer       *payloadWriter
	sig          *signals
	urgent       []byte
	progressAt   time.Time
	progressOwed bool

	// Only the run loop uses these fields, so they need no lock.
	client      *codexClient
	queue       []queued
	lastList    time.Time
	lastAccount time.Time
	nextStart   time.Time
	backoff     time.Duration
	nextClaude  time.Time
	nextACP     time.Time
	claudeCheck chan struct{}
}

type queued struct {
	packet
	received time.Time
}

type sessionView struct {
	codex           string
	claude          bool
	claudeInstalled bool
	acp             bool
	hello           time.Time
	threads         int
	problem         string
}

func newSession(wowDir string, origins map[string]string, onTick func()) *session {
	return &session{
		ctx: context.Background(), wowDir: wowDir, origins: origins, onTick: onTick, findAgent: findInstalled, codex: "error",
		threads: map[string]*threadState{}, claude: map[string]*claudeThread{}, acp: map[string]*acpThread{}, acpPaths: map[string]string{},
		acks: map[string][]int64{}, logSeen: map[string]bool{}, dirty: true, wake: make(chan struct{}, 1),
		mcpWanted: map[string]bool{}, serverNames: map[string]string{},
	}
}

func (s *session) view() sessionView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sessionView{codex: s.codex, claude: s.claudePath != "", claudeInstalled: s.claudeInstalled, acp: len(s.acpPaths) > 0, hello: s.hello, threads: len(s.order) + len(s.claude) + len(s.acp), problem: firstOf(s.watchErr, s.writeErr, s.codexErr)}
}

func (s *session) run(ctx context.Context) {
	s.ctx = ctx
	raw, packets := make(chan packet, 64), make(chan packet, 64)
	s.writer = &payloadWriter{path: payloadPath(s.wowDir)}
	s.sig = openSignals(s.wowDir)
	s.restoreAcks()
	s.loadClaude(filepath.Join(configDir(), "claude-threads.json"))
	s.loadACP(filepath.Join(configDir(), "acp-threads.json"))
	watched := make(chan struct{})
	go func() {
		if err := watchOutbox(ctx, filepath.Join(s.wowDir, "WTF", "Account"), raw, s.setShort); err != nil {
			s.mu.Lock()
			s.watchErr = "Couldn't watch WoW's files: " + oneLine(err.Error()) + ". Restart thott.bot chat after checking folder access."
			s.mu.Unlock()
			logf("%s", s.view().problem)
			s.onTick()
		}
		close(watched)
	}()
	logged := make(chan struct{})
	go func() {
		watchLog(ctx, logPath(s.wowDir), raw, s.onSync)
		close(logged)
	}()
	delivered := make(chan struct{})
	go func() {
		s.deliver(ctx, raw, packets)
		close(delivered)
	}()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			<-watched
			<-logged
			<-delivered
			s.shutdown()
			return
		case <-s.wake:
			s.publish(time.Now(), true)
			continue
		case p := <-packets:
			s.receive(p)
		case <-tick.C:
		}
		now := time.Now()
		s.superviseCodex(now)
		s.superviseClaude(now)
		s.superviseACP(now)
		s.drain(now)
		s.write(time.Now())
		s.refresh(now)
		s.write(now)
		s.onTick()
	}
}

// deliver runs apart from the frame reader, because the frame reader must never wait on a file write. The addon
// changes AddOns.txt every 40 ms, and each missed frame costs a repair frame.
func (s *session) deliver(ctx context.Context, raw <-chan packet, out chan<- packet) {
	for {
		select {
		case <-ctx.Done():
			return
		case p := <-raw:
			if !s.ack(p) {
				continue
			}
			s.write(time.Now())
			select {
			case out <- p:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (s *session) shutdown() {
	s.detachClaude()
	s.detachACP()
	if s.client != nil {
		s.client.close()
		s.client = nil
		logf("Closed the Codex connection; Codex finishes on its own")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	p := payload{V: protocolVersion, Helper: version, Codex: "offline", Note: offlineNote, Acks: s.ackList()}
	s.mu.Unlock()
	// The signal makes the addon load the offline payload. The payload names the files the next app raises first, so
	// the addon sees that app start.
	ready := s.sig.cursor("ready")
	if ready > 0 {
		p.Signal = &payloadSignal{Ready: (ready + 1) % (signalCount + 1), Progress: s.sig.cursor("progress")}
	}
	if _, err := s.writer.write(p, time.Now()); err != nil {
		logf("Couldn't write the offline payload: %v", err)
		return
	}
	s.sig.raise("ready")
	s.sig.flush()
}

func (s *session) receive(p packet) {
	if p.Rebuilt > 0 {
		logf("Packet %s #%d (%s) from %s, %d of its blocks rebuilt from repair frames%s", p.Type, int64(p.Seq), p.Session, p.File, p.Rebuilt, p.M)
	} else {
		logf("Packet %s #%d (%s) from %s%s", p.Type, int64(p.Seq), p.Session, p.File, p.M)
	}
	// Any packet shows the addon is running. The app can start after the addon's hello, which then reads as old.
	s.mu.Lock()
	s.hello = time.Now()
	s.mu.Unlock()
	s.queue = append(s.queue, queued{p, time.Now()})
}

func (s *session) drain(now time.Time) {
	pending := s.queue[:0]
	for _, q := range s.queue {
		if q.Type != "hello" && q.Type != "read" && !s.forClaude(q.packet) && !s.forACP(q.packet) && !s.ready() {
			if now.Sub(q.received) < 10*time.Minute {
				pending = append(pending, q)
			} else {
				logf("Dropped %s #%d: Codex wasn't ready for ten minutes", q.Type, int64(q.Seq))
			}
			continue
		}
		s.handle(q.packet)
	}
	clear(s.queue[len(pending):])
	s.queue = pending
}

// Keep a list of each session's newest seqs, not only the highest. Then a packet lost between two delivered packets
// does not read as delivered. A packet older than a full list is one the app read again, as when the client's log
// starts over.
func (s *session) ack(p packet) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	seq, list := int64(p.Seq), s.acks[p.Session]
	if p.Log && !s.logSeen[p.Session] {
		s.logSeen[p.Session], s.dirty = true, true
	}
	if slices.Contains(list, seq) || len(list) == maxAcks && seq < slices.Min(list) {
		return false
	}
	list = append(list, seq)
	s.acks[p.Session] = list[max(0, len(list)-maxAcks):]
	s.dirty = true
	for len(s.acks) > 16 {
		oldest := slices.Min(slices.Collect(maps.Keys(s.acks)))
		delete(s.acks, oldest)
		delete(s.logSeen, oldest)
	}
	return true
}

// poke publishes an urgent change without waiting for the run loop's next tick.
func (s *session) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *session) notifySynced() {
	s.mu.Lock()
	s.dirty = true
	s.mu.Unlock()
	s.poke()
}

// A packet's repair frames can outlive an app restart. The last app's acks keep the next one from running it again.
func (s *session) restoreAcks() {
	if p, err := readPayload(s.writer.path); err == nil && len(p.Acks) > 0 {
		s.mu.Lock()
		s.acks = p.Acks
		s.mu.Unlock()
	}
}

func (s *session) setShort(short [][3]int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.short, s.shortDirty = short, true
}

func (s *session) ackList() map[string][]int64 {
	out := make(map[string][]int64, len(s.acks))
	for session, seqs := range s.acks {
		out[session] = slices.Clone(seqs)
	}
	return out
}

func (s *session) handle(p packet) {
	if p.Type == "create" {
		if why := s.refuse(p); why != "" {
			logf("Didn't start the task from %s #%d: %s", p.Session, int64(p.Seq), why)
			s.failTask(p, agentFor(p.Model), "thott.bot chat didn't start this task: "+why+".")
			return
		}
	}
	if s.forClaude(p) {
		s.handleClaude(p)
		return
	}
	if s.forACP(p) {
		s.handleACP(p)
		return
	}
	switch p.Type {
	case "hello":
		logf("Addon %s is running", p.Addon)
	case "copy":
		if p.Text != "" {
			if err := copyToClipboard(p.Text); err != nil {
				logf("Couldn't copy to clipboard: %v", err)
			}
		}
	case "read":
		s.mu.Lock()
		if t := s.threads[p.Thread]; t != nil {
			t.readAt = t.info.UpdatedAt
			s.dirty = true
		}
		s.mu.Unlock()
	case "create":
		s.create(p)
	case "reply":
		s.reply(p)
	case "approve", "deny":
		s.answer(p, p.Type == "approve")
	case "stop":
		s.stopTurn(p)
	case "rename":
		s.renameThread(p)
	default:
		logf("Ignored unknown packet type %q", p.Type)
	}
}

func (s *session) claudeThreads() []*claudeThread {
	return slices.SortedFunc(maps.Values(s.claude), func(a, b *claudeThread) int { return cmp.Compare(b.Updated, a.Updated) })
}

func (s *session) offeredModels() []payloadModel {
	out := slices.Clone(s.models)
	if s.claudePath != "" {
		hasDefault := slices.ContainsFunc(out, func(m payloadModel) bool { return m.Default })
		if len(s.claudeModels) > 0 {
			for _, m := range s.claudeModels {
				if hasDefault {
					m.Default = false
				}
				out = append(out, m)
			}
		} else {
			out = append(out, claudeModels(hasDefault)...)
		}
	}
	if len(s.acpPaths) > 0 {
		out = append(out, s.acpModels(slices.ContainsFunc(out, func(m payloadModel) bool { return m.Default }))...)
	}
	return out
}

const maxOfferedProjects = 8

func isWithinDir(path, root string) bool {
	if path == "" || root == "" {
		return false
	}
	cleanPath := filepath.Clean(path)
	cleanRoot := filepath.Clean(root)
	if strings.EqualFold(cleanPath, cleanRoot) {
		return true
	}
	rel, err := filepath.Rel(cleanRoot, cleanPath)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func tempRoots() []string {
	var roots []string
	seen := map[string]bool{}
	add := func(r string) {
		if r == "" {
			return
		}
		clean := filepath.Clean(r)
		if !seen[clean] {
			seen[clean] = true
			roots = append(roots, clean)
		}
		if resolved, err := filepath.EvalSymlinks(clean); err == nil {
			resolved = filepath.Clean(resolved)
			if !seen[resolved] {
				seen[resolved] = true
				roots = append(roots, resolved)
			}
		}
	}
	add("/tmp")
	add("/private/tmp")
	add(os.TempDir())
	return roots
}

func isTempProject(cwd, home string) bool {
	clean := filepath.Clean(cwd)
	// Filter Codex's auto-generated per-prompt folders (Documents/Codex/<date>/<prompt-slug>).
	if home != "" && isWithinDir(clean, filepath.Join(home, "Documents", "Codex")) {
		return true
	}
	if strings.Contains(strings.ToLower(filepath.ToSlash(clean)), "/documents/codex/") {
		return true
	}
	roots := tempRoots()
	// When HOME itself lives inside a temp dir (e.g. unit tests), allow folders inside HOME
	// except explicit Temp subfolders. On real Windows systems, HOME is outside Temp while
	// os.TempDir() (AppData\Local\Temp) sits inside HOME, so always check temp roots first.
	homeInTemp := false
	if home != "" {
		for _, root := range roots {
			if isWithinDir(home, root) {
				homeInTemp = true
				break
			}
		}
	}
	if homeInTemp && isWithinDir(clean, home) {
		return false
	}
	for _, root := range roots {
		if isWithinDir(clean, root) {
			return true
		}
	}
	return false
}

func validProjectDir(cwd, home string) bool {
	if cwd == "" || isTempProject(cwd, home) {
		return false
	}
	info, err := os.Stat(cwd)
	return err == nil && info.IsDir()
}

func (s *session) offeredProjects() []payloadProject {
	var projects []payloadProject
	seen := map[string]bool{}
	home, _ := os.UserHomeDir()
	add := func(cwd string) {
		if len(projects) >= maxOfferedProjects || cwd == "" || seen[cwd] || !validProjectDir(cwd, home) {
			return
		}
		seen[cwd] = true
		projects = append(projects, payloadProject{Label: filepath.Base(cwd), Cwd: cwd})
	}
	for _, id := range s.order {
		add(s.threads[id].info.Cwd)
	}
	for _, t := range s.claudeThreads() {
		add(t.Cwd)
	}
	for _, t := range s.acpThreads() {
		add(t.Cwd)
	}
	if home != "" && len(projects) == 0 && (s.codex == "ready" || s.claudePath != "" || len(s.acpPaths) > 0) {
		add(home)
	}
	return projects
}

func (s *session) payload() payload {
	p := payload{V: protocolVersion, Helper: version, Codex: s.codex, Note: codexNotes[s.codex], Acks: s.ackList(), Short: s.short, Models: s.offeredModels(), Projects: s.offeredProjects()}
	if s.syncedAt != nil {
		p.SyncedAt = s.syncedAt()
	}
	for session := range s.logSeen {
		if p.Lanes == nil {
			p.Lanes = map[string]string{}
		}
		p.Lanes[session] = "log"
	}
	p.Starting = !s.claudeChecked || !s.listed && s.codex != "missing" && s.codex != "signed-out" && s.codexErr == ""
	if s.claudePath != "" || len(s.acpPaths) > 0 {
		if s.codex == "missing" {
			p.Note = ""
		}
	} else if s.codex == "missing" && s.claudeInstalled {
		p.Note = claudeSignInNote
	}
	pending := map[string]*approval{}
	for _, a := range slices.Backward(s.approvals) {
		pending[a.thread] = a
	}
	var threads []payloadThread
	for _, id := range s.order {
		threads = append(threads, s.threads[id].payload(pending[id]))
	}
	for _, t := range s.claudeThreads() {
		threads = append(threads, t.payload())
	}
	for _, t := range s.acpThreads() {
		threads = append(threads, t.payload())
	}
	slices.SortStableFunc(threads, func(a, b payloadThread) int { return cmp.Compare(b.Updated, a.Updated) })
	p.Threads = append(slices.Clone(s.failed), threads...)
	return p
}

func (s *session) write(now time.Time) { s.publish(now, false) }

// publish writes the payload when it changed and raises the signal that makes the addon load it. With urgentOnly it
// leaves a change that is only a running task's latest step for the next tick.
//
// It writes the file under writeMu, outside s.mu. Then the acker and the loop do not hold the shared state while the
// disk or a Windows reader is slow.
func (s *session) publish(now time.Time, urgentOnly bool) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.sig.flush()
	owed := s.progressOwed && now.Sub(s.progressAt) >= progressEvery
	s.mu.Lock()
	if !s.dirty && !s.shortDirty && !owed || s.closed {
		s.mu.Unlock()
		return
	}
	p := s.payload()
	dirty, shortDirty := s.dirty, s.shortDirty
	s.dirty, s.shortDirty = false, false
	s.mu.Unlock()
	restore := func() {
		s.dirty, s.shortDirty = s.dirty || dirty, s.shortDirty || shortDirty
	}

	urgent := urgentView(p)
	isUrgent := !bytes.Equal(urgent, s.urgent)
	if urgentOnly && !isUrgent {
		s.mu.Lock()
		restore()
		s.mu.Unlock()
		return
	}
	cursors := map[string]int{"ready": s.sig.cursor("ready"), "progress": s.sig.cursor("progress")}
	view := func() *payloadSignal {
		if cursors["ready"] == 0 && cursors["progress"] == 0 {
			return nil
		}
		return &payloadSignal{Ready: cursors["ready"], Progress: cursors["progress"]}
	}
	p.Signal = view()
	body := s.writer.encode(p, now)
	changed := !bytes.Equal(body, s.writer.body)
	// A payload that changed only in what the app is short of is written and not signalled.
	quiet := !dirty && !owed
	kind := ""
	switch {
	case isUrgent:
		kind = "ready"
	case !changed && !owed:
		return
	case !quiet && now.Sub(s.progressAt) >= progressEvery:
		kind = "progress"
	}
	// The payload names the file after the one about to be raised, so the addon that loads it watches a fresh file.
	if cursors[kind] > 0 {
		cursors[kind] = (cursors[kind] + 1) % (signalCount + 1)
		p.Signal = view()
		body = s.writer.encode(p, now)
	}
	_, err := s.writer.commit(body, now)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		restore()
		s.dirty = true
		msg := "Couldn't write the payload: " + err.Error()
		if msg != s.writeErr {
			logf("%s", msg)
		}
		s.writeErr = msg
		return
	}
	s.writeErr = ""
	s.urgent = urgent
	if kind != "" || !quiet {
		s.progressOwed = kind == ""
	}
	if kind == "progress" {
		s.progressAt = now
	}
	s.sig.raise(kind)
	s.sig.flush()
}

// The addon adopts the failed thread by its origin.
func (s *session) failTask(p packet, agent, why string) {
	origin := fmt.Sprintf("%s:%d", p.Session, int64(p.Seq))
	title, _, _ := strings.Cut(strings.TrimSpace(p.Text), "\n")
	failed := payloadThread{
		ID: origin, Agent: agent, Origin: origin, Title: trimText(title, 120), State: "error",
		Project: filepath.Base(p.Cwd), Cwd: p.Cwd, Model: p.Model, Effort: p.Effort,
		Updated: time.Now().Unix(), Error: oneLine(why),
		Turns: []payloadTurn{{Role: "user", Text: p.Text, At: int64(p.At)}},
	}
	s.mu.Lock()
	s.failed = append([]payloadThread{failed}, s.failed[:min(len(s.failed), 4)]...)
	s.dirty = true
	s.mu.Unlock()
}

func agentFor(model string) string {
	if strings.HasPrefix(model, claudePrefix) {
		return "claude"
	}
	if id := acpAgentFromModel(model); id != "" {
		return id
	}
	return "codex"
}

// Anything that runs in WoW can write a packet. So start a task only in a folder, with a model and an effort, that
// the app offered.
func (s *session) refuse(p packet) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.ContainsFunc(s.offeredProjects(), func(project payloadProject) bool { return project.Cwd == p.Cwd }) {
		if p.Cwd != "" {
			if info, err := os.Stat(p.Cwd); err != nil || !info.IsDir() {
				return "that project folder no longer exists"
			}
		}
		return "its folder isn't one the app offered"
	}
	models := s.offeredModels()
	i := slices.IndexFunc(models, func(m payloadModel) bool { return m.ID == p.Model })
	if i < 0 {
		return "its model isn't one the app offered"
	}
	if p.Effort != "" && !slices.Contains(models[i].Efforts, p.Effort) {
		return "its effort isn't one the app offered"
	}
	return ""
}

func oneLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return trimText(line, 200)
}

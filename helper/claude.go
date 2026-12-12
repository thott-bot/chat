package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const claudePrefix = "claude:"

var claudeEfforts = []string{"low", "medium", "high", "xhigh", "max"}

var claudeFileTools = map[string]bool{"Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true}

type claudeThread struct {
	ID          string        `json:"id"`
	Title       string        `json:"title"`
	Cwd         string        `json:"cwd"`
	Model       string        `json:"model"`
	Effort      string        `json:"effort"`
	Updated     int64         `json:"updated"`
	ReadAt      int64         `json:"readAt"`
	Origin      string        `json:"origin,omitempty"`
	Started     bool          `json:"started"`
	ContextLeft *int          `json:"contextLeft,omitempty"`
	Turns       []payloadTurn `json:"turns"`

	run *claudeRun
	err string
}

type claudeRun struct {
	agentProcess

	since     int64
	activity  string
	act       activity
	tools     map[string]claudeToolUse
	answer    string
	usage     claudeUsage
	model     string
	approvals []*claudeApproval
	queue     []packet
	stopping  bool
	finished  bool
}

type claudeApproval struct {
	id, kind, text, reason string
	toolName, question     string
	options                []string
	input                  json.RawMessage
	suggestions            json.RawMessage
}

type claudeToolUse struct {
	name  string
	input claudeInput
}

type claudeUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

type claudeInput struct {
	Command      string `json:"command"`
	Description  string `json:"description"`
	FilePath     string `json:"file_path"`
	NotebookPath string `json:"notebook_path"`
	Pattern      string `json:"pattern"`
	Query        string `json:"query"`
	URL          string `json:"url"`
}

type claudeMessage struct {
	Type            string  `json:"type"`
	Subtype         string  `json:"subtype"`
	Status          string  `json:"status"`
	Summary         string  `json:"summary"`
	Description     string  `json:"description"`
	RequestID       string  `json:"request_id"`
	ParentToolUseID *string `json:"parent_tool_use_id"`
	Event           struct {
		Type         string `json:"type"`
		ContentBlock struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"content_block"`
	} `json:"event"`
	Request         struct {
		Subtype               string          `json:"subtype"`
		ToolName              string          `json:"tool_name"`
		DisplayName           string          `json:"display_name"`
		Description           string          `json:"description"`
		Input                 json.RawMessage `json:"input"`
		PermissionSuggestions json.RawMessage `json:"permission_suggestions"`
	} `json:"request"`
	Message struct {
		Model   string `json:"model"`
		Content []struct {
			Type      string          `json:"type"`
			ID        string          `json:"id"`
			Text      string          `json:"text"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
			ToolUseID string          `json:"tool_use_id"`
			IsError   bool            `json:"is_error"`
		} `json:"content"`
		Usage *claudeUsage `json:"usage"`
	} `json:"message"`
	Result     string   `json:"result"`
	IsError    bool     `json:"is_error"`
	Errors     []string `json:"errors"`
	ModelUsage map[string]struct {
		ContextWindow int64 `json:"contextWindow"`
	} `json:"modelUsage"`
}

func claudeModels(codexDefault bool) []payloadModel {
	return []payloadModel{
		{ID: claudePrefix + "opus", Label: "Claude Opus", Default: !codexDefault, Effort: "high", Efforts: claudeEfforts},
		{ID: claudePrefix + "sonnet", Label: "Claude Sonnet", Effort: "high", Efforts: claudeEfforts},
	}
}

func (s *session) superviseClaude(now time.Time) {
	if s.claudeCheck != nil {
		select {
		case <-s.claudeCheck:
			s.claudeCheck = nil
		default:
			return
		}
	}
	s.mu.Lock()
	checked, signedIn, installed, recheck := s.claudeChecked, s.claudePath != "", s.claudeInstalled, s.claudeRecheck
	if recheck {
		s.claudeRecheck = false
	}
	s.mu.Unlock()
	if checked && signedIn && !recheck {
		return
	}
	if !recheck && now.Before(s.nextClaude) {
		return
	}
	interval := 60 * time.Second
	if installed {
		interval = 30 * time.Second
	}
	s.nextClaude = now.Add(interval)
	done := make(chan struct{})
	s.claudeCheck = done
	go func() {
		if s.setClaudeAvailability(checkClaude(s.ctx, s.findAgent("claude"))) {
			s.write(time.Now())
		}
		close(done)
	}()
}

type claudeAvailability struct {
	path, configDir     string
	installed, loggedIn bool
	models              []payloadModel
}

type claudeInitModel struct {
	Value                 string   `json:"value"`
	ResolvedModel         string   `json:"resolvedModel"`
	DisplayName           string   `json:"displayName"`
	Overflow              bool     `json:"overflow"`
	SupportsEffort        bool     `json:"supportsEffort"`
	SupportedEffortLevels []string `json:"supportedEffortLevels"`
}

func parseClaudeInitModels(raw []claudeInitModel) []payloadModel {
	defaultResolved := ""
	for _, m := range raw {
		if m.Value == "default" {
			defaultResolved = m.ResolvedModel
			break
		}
	}
	var out []payloadModel
	hasDefault := false
	overflowCount := 0
	for _, m := range raw {
		if m.Value == "" || m.Value == "default" {
			continue
		}
		if m.Overflow {
			if overflowCount >= 8 {
				continue
			}
			overflowCount++
		}
		var efforts []string
		effort := ""
		if m.SupportsEffort && len(m.SupportedEffortLevels) > 0 {
			efforts = slices.Clone(m.SupportedEffortLevels)
			if slices.Contains(efforts, "high") {
				effort = "high"
			} else {
				effort = efforts[0]
			}
		}
		isDef := !m.Overflow && defaultResolved != "" && (m.ResolvedModel == defaultResolved || m.Value == defaultResolved)
		if isDef {
			hasDefault = true
		}
		out = append(out, payloadModel{
			ID:       claudePrefix + m.Value,
			Label:    firstOf(strings.TrimSpace(m.DisplayName), m.Value),
			Default:  isDef,
			Effort:   effort,
			Efforts:  efforts,
			Overflow: m.Overflow,
		})
	}
	if len(out) > 0 && !hasDefault {
		out[0].Default = true
	}
	return out
}

func probeClaudeModels(ctx context.Context, path string) []payloadModel {
	cmd := agentCommand(path, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose")
	cmd.Env = agentEnv(path)
	cmd.Stdin = strings.NewReader(`{"type":"control_request","request_id":"init-models","request":{"subtype":"initialize"}}` + "\n")
	cmd.WaitDelay = 2 * time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	if err := startAgent(cmd); err != nil {
		return nil
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case <-waited:
	case <-ctx.Done():
		return nil
	case <-time.After(10 * time.Second):
		logf("Claude Code model probe timed out after 10s; using default models")
		return nil
	}
	for line := range strings.SplitSeq(out.String(), "\n") {
		var env struct {
			Type     string `json:"type"`
			Response struct {
				Subtype  string `json:"subtype"`
				Response struct {
					Models []claudeInitModel `json:"models"`
				} `json:"response"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(line), &env) == nil && env.Type == "control_response" && env.Response.Subtype == "success" && len(env.Response.Response.Models) > 0 {
			return parseClaudeInitModels(env.Response.Response.Models)
		}
	}
	return nil
}

// The auth command reads credentials with Claude Code's own code. Do not call this on the packet loop. A sign-in
// check must not delay a message or a streamed reply.
func checkClaude(ctx context.Context, path string) claudeAvailability {
	if path == "" {
		return claudeAvailability{}
	}
	found := claudeAvailability{installed: true, configDir: claudeConfigDir()}
	cmd := agentCommand(path, "auth", "status")
	cmd.Env = agentEnv(path)
	cmd.WaitDelay = 2 * time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	if err := startAgent(cmd); err != nil {
		return found
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	// `claude auth status` answers in about 0.1 s (observed). After 5 s, stop the wait but not the process. The app
	// never stops an agent.
	var err error
	select {
	case err = <-waited:
	case <-ctx.Done():
		return found
	case <-time.After(10 * time.Second):
		logf("Claude Code auth check timed out after 10s (%s)", path)
		return found
	}
	var status struct {
		LoggedIn        bool   `json:"loggedIn"`
		ConfigDirectory string `json:"configDirectory"`
	}
	if err == nil && json.Unmarshal(out.Bytes(), &status) == nil && status.LoggedIn {
		found.path, found.loggedIn = path, true
		if status.ConfigDirectory != "" {
			found.configDir = status.ConfigDirectory
		}
		found.models = probeClaudeModels(ctx, path)
	}
	return found
}

func (s *session) setClaudeAvailability(found claudeAvailability) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := !s.claudeChecked
	s.claudeChecked = true
	if s.claudeInstalled != found.installed || s.claudePath != found.path || s.claudeConfig != found.configDir || !slices.EqualFunc(s.claudeModels, found.models, func(a, b payloadModel) bool {
		return a.ID == b.ID && a.Label == b.Label && a.Default == b.Default && a.Effort == b.Effort && a.Overflow == b.Overflow && slices.Equal(a.Efforts, b.Efforts)
	}) {
		logf("Claude Code installed=%t signed-in=%t models=%d", found.installed, found.loggedIn, len(found.models))
		s.claudeInstalled, s.claudePath, s.claudeConfig, s.claudeModels = found.installed, found.path, found.configDir, found.models
		changed = true
	}
	if changed {
		s.dirty = true
	}
	return changed
}

func (s *session) loadClaude(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dirty = true
	s.claudeFile = path
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var threads []*claudeThread
	if err := json.Unmarshal(data, &threads); err != nil {
		logf("Couldn't read %s: %v", path, err)
		return
	}
	for _, t := range threads {
		s.claude[t.ID] = t
	}
}

func (s *session) saveClaude() {
	threads := slices.SortedFunc(maps.Values(s.claude), func(a, b *claudeThread) int { return cmp.Compare(b.Updated, a.Updated) })
	for _, t := range threads[min(len(threads), maxThreads):] {
		if t.run == nil {
			delete(s.claude, t.ID)
		}
	}
	threads = threads[:min(len(threads), maxThreads)]
	if s.claudeFile == "" {
		return
	}
	data, err := json.MarshalIndent(threads, "", "  ")
	if err == nil {
		err = writeFileAtomic(s.claudeFile, append(data, '\n'))
	}
	if err != nil {
		logf("Couldn't save Claude threads: %v", err)
	}
}

func (s *session) forClaude(p packet) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.Type == "create" {
		return strings.HasPrefix(p.Model, claudePrefix)
	}
	return s.claude[p.Thread] != nil
}

func (s *session) handleClaude(p packet) {
	s.mu.Lock()
	start := s.applyClaude(p)
	s.mu.Unlock()
	if start != nil {
		start()
	}
}

// The caller holds s.mu. If p must start Claude Code, applyClaude returns the start. Run it after you release
// s.mu, because it reads Claude's config and starts the process.
func (s *session) applyClaude(p packet) (start func()) {
	s.dirty = true
	t := s.claude[p.Thread]
	if p.Type != "create" && t == nil {
		return nil
	}
	switch p.Type {
	case "create":
		now := time.Now().Unix()
		title := oneLine(p.Text)
		if title == "" {
			title = "Untitled thread"
		}
		t = &claudeThread{
			ID: newUUID(), Title: trimText(title, 120), Cwd: p.Cwd, Model: p.Model, Effort: p.Effort,
			Updated: now, ReadAt: now, Origin: fmt.Sprintf("%s:%d", p.Session, int64(p.Seq)),
		}
		s.claude[t.ID] = t
		logf("Started Claude session %s in %s for %s", t.ID, t.Cwd, t.Origin)
		start = s.claudeSend(t, p)
	case "reply":
		if strings.HasPrefix(p.Model, claudePrefix) && (slices.ContainsFunc(s.claudeModels, func(m payloadModel) bool { return m.ID == p.Model }) || slices.ContainsFunc(claudeModels(false), func(m payloadModel) bool { return m.ID == p.Model })) {
			t.Model = p.Model
		}
		if p.Effort != "" && slices.Contains(claudeEfforts, p.Effort) {
			t.Effort = p.Effort
		}
		start = s.claudeSend(t, p)
	case "approve", "deny":
		s.claudeAnswer(t, p.Approval, p.Type == "approve", p.Always, p.Choice)
	case "stop":
		s.claudeStop(t)
	case "read":
		t.ReadAt = t.Updated
	case "rename":
		title := trimText(oneLine(p.Title), 120)
		if title == "" || title == t.Title {
			return nil
		}
		if err := renameClaudeSession(firstOf(s.claudeConfig, claudeConfigDir()), t.ID, title); err != nil {
			logf("Couldn't write Claude transcript rename for %s (%v); keeping title locally", t.ID, err)
		}
		t.Title = title
		t.err = ""
	default:
		return nil
	}
	s.saveClaude()
	return start
}

func (s *session) claudeSend(t *claudeThread, p packet) func() {
	t.err = ""
	if r := t.run; r != nil && !r.finished {
		r.queue = append(r.queue, p)
		logf("Queued the player's message for Claude session %s", t.ID)
		return nil
	}
	if s.claudePath == "" {
		t.err = claudeSignInNote
		return nil
	}
	t.addUser(p)
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--include-partial-messages",
		"--model", strings.TrimPrefix(t.Model, claudePrefix), "--permission-prompt-tool", "stdio"}
	if t.Effort != "" {
		args = append(args, "--effort", t.Effort)
	}
	if t.Started {
		args = append(args, "--resume", t.ID)
	} else {
		args = append(args, "--session-id", t.ID)
	}
	// Set t.run before the start, so the reader treats the first events and an early exit as the current run.
	r := &claudeRun{tools: map[string]claudeToolUse{}, since: time.Now().Unix()}
	t.run = r
	path, configDir, cwd := s.claudePath, firstOf(s.claudeConfig, claudeConfigDir()), t.Cwd
	return func() {
		if cwd != "" {
			if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
				s.mu.Lock()
				defer s.mu.Unlock()
				s.dirty = true
				t.run, t.err = nil, "That project folder no longer exists. Pick another project."
				logf("Couldn't start Claude for session %s: folder %q doesn't exist", t.ID, cwd)
				return
			}
		}
		names := claudeServerNames(configDir, cwd)
		err := r.start(path, cwd, args, func(line []byte) { s.claudeEvent(t, r, line) }, func() { s.claudeExited(t, r) })
		s.mu.Lock()
		defer s.mu.Unlock()
		s.dirty = true
		if err != nil {
			t.run, t.err = nil, oneLine("Claude couldn't start: "+err.Error())
			logf("Couldn't start Claude for session %s: %v", t.ID, err)
			return
		}
		if t.run == r {
			r.act.serverNames = names
			s.claudeWrite(t, r, p)
		}
	}
}

func (t *claudeThread) addUser(p packet) {
	now := time.Now().Unix()
	t.Updated, t.ReadAt = now, now
	t.addTurns(payloadTurn{Role: "user", Text: p.Text, At: now, Context: true})
}

func (t *claudeThread) addTurns(turns ...payloadTurn) {
	for i := range turns {
		turns[i].Text = trimText(turns[i].Text, maxText)
	}
	t.Turns = append(t.Turns, turns...)
	t.Turns = t.Turns[max(0, len(t.Turns)-maxTurnEntries):]
}

func (s *session) claudeWrite(t *claudeThread, r *claudeRun, p packet) {
	r.since = time.Now().Unix()
	msg := map[string]any{"type": "user", "message": map[string]string{"role": "user", "content": prompt(p)}}
	if err := r.send(msg); err != nil {
		logf("Couldn't send the player's message to Claude session %s: %v", t.ID, err)
		return
	}
	logf("Sent the player's message to Claude session %s", t.ID)
}

func (s *session) claudeAnswer(t *claudeThread, id string, allow, always bool, choice string) {
	r := t.run
	i := -1
	if r != nil {
		i = slices.IndexFunc(r.approvals, func(a *claudeApproval) bool { return a.id == id })
	}
	if i < 0 {
		logf("Approval %s is no longer pending", id)
		return
	}
	a := r.approvals[i]
	r.approvals = slices.Delete(r.approvals, i, i+1)
	decision := map[string]any{"behavior": "deny", "message": "The player denied this from the game."}
	if allow {
		updatedInput := any(a.input)
		if a.kind == "question" && a.question != "" && choice != "" {
			rawMap := map[string]any{}
			_ = json.Unmarshal(a.input, &rawMap)
			rawMap["answers"] = map[string]string{a.question: choice}
			updatedInput = rawMap
		}
		decision = map[string]any{"behavior": "allow", "updatedInput": updatedInput}
		if always && a.kind != "plan" && a.kind != "question" {
			if len(a.suggestions) > 2 && a.suggestions[0] == '[' {
				decision["updatedPermissions"] = a.suggestions
			} else if a.toolName != "" {
				decision["updatedPermissions"] = []map[string]any{{
					"type":        "addRules",
					"rules":       []map[string]string{{"toolName": a.toolName}},
					"behavior":    "allow",
					"destination": "session",
				}}
			}
		}
	}
	msg := map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": a.id, "response": decision}}
	if err := r.send(msg); err != nil {
		logf("Couldn't answer approval %s: %v", a.id, err)
		return
	}
	logf("Player chose %s for approval %s in Claude session %s", decision["behavior"], a.id, t.ID)
}

func (s *session) claudeStop(t *claudeThread) {
	r := t.run
	if r == nil || r.finished {
		logf("Nothing is running in Claude session %s", t.ID)
		return
	}
	r.stopping, r.approvals = true, nil
	msg := map[string]any{"type": "control_request", "request_id": "stop-" + newUUID(), "request": map[string]string{"subtype": "interrupt"}}
	if err := r.send(msg); err != nil {
		logf("Couldn't stop Claude session %s: %v", t.ID, err)
		return
	}
	logf("Stopped the turn in Claude session %s", t.ID)
}

func (s *session) claudeExited(t *claudeThread, r *claudeRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || t.run != r {
		return
	}
	t.run = nil
	s.dirty = true
	s.poke()
	if r.finished {
		return
	}
	if !r.stopping {
		s.claudeRecheck = true
	}
	reason := r.exitReason()
	logf("Claude stopped in session %s: %s", t.ID, reason)
	t.addTurns(r.entries(time.Now().Unix())...)
	t.err, t.Updated = oneLine("Claude stopped: "+reason), time.Now().Unix()
	s.saveClaude()
}

func (s *session) claudeEvent(t *claudeThread, r *claudeRun, line []byte) {
	var m claudeMessage
	json.Unmarshal(line, &m)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || t.run != r {
		return
	}
	s.dirty = true
	s.poke()
	switch m.Type {
	case "system":
		t.Started = t.Started || m.Subtype == "init"
		switch m.Subtype {
		case "status":
			if status := strings.TrimSpace(m.Status); status != "" {
				r.activity = strings.ToUpper(status[:1]) + status[1:]
			} else {
				r.activity = ""
			}
		case "task_summary", "task_progress":
			if line := firstOf(strings.TrimSpace(m.Summary), strings.TrimSpace(m.Description)); line != "" {
				r.activity = trimText(oneLine(line), 80)
			}
		}
	case "stream_event":
		if m.ParentToolUseID != nil {
			return
		}
		switch m.Event.Type {
		case "content_block_start":
			switch m.Event.ContentBlock.Type {
			case "thinking":
				r.activity = "Thinking"
			case "text":
				r.activity = "Writing"
			case "tool_use":
				if name := m.Event.ContentBlock.Name; name != "" {
					r.activity = describeClaude(name, claudeInput{}, r.act.serverNames)
				}
			}
		case "content_block_stop":
			if r.activity == "Writing" || r.activity == "Thinking" {
				r.activity = ""
			}
		}
	case "assistant":
		if m.ParentToolUseID != nil {
			return
		}
		t.Started = true
		if m.Message.Usage != nil {
			r.usage, r.model = *m.Message.Usage, m.Message.Model
		}
		for _, c := range m.Message.Content {
			switch c.Type {
			case "text":
				r.answer = c.Text
				if r.activity == "Writing" {
					r.activity = ""
				}
			case "tool_use":
				var in claudeInput
				json.Unmarshal(c.Input, &in)
				r.tools[c.ID] = claudeToolUse{c.Name, in}
				r.activity = firstOf(trimText(oneLine(in.Description), 80), describeClaude(c.Name, in, r.act.serverNames))
			}
		}
	case "user":
		for _, c := range m.Message.Content {
			if c.Type == "tool_result" && m.ParentToolUseID == nil {
				if tool, ok := r.tools[c.ToolUseID]; ok && !c.IsError {
					r.act.addClaude(tool.name, tool.input, t.Cwd)
				}
				r.activity = ""
			}
		}
	case "control_request":
		if m.Request.Subtype != "can_use_tool" {
			logf("Declined Claude request %s: the addon can't answer it", m.Request.Subtype)
			r.send(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": m.RequestID, "error": "thott.bot chat can't answer " + m.Request.Subtype}})
			return
		}
		r.approvals = append(r.approvals, claudeApprovalFor(m, t.Cwd))
		logf("Claude asks the player to approve in session %s: %s", t.ID, m.Request.ToolName)
	case "control_cancel_request":
		r.approvals = slices.DeleteFunc(r.approvals, func(a *claudeApproval) bool { return a.id == m.RequestID })
	case "result":
		s.claudeFinish(t, r, m)
	}
}

func claudeApprovalFor(m claudeMessage, cwd string) *claudeApproval {
	var in claudeInput
	json.Unmarshal(m.Request.Input, &in)
	a := &claudeApproval{
		id: m.RequestID, toolName: m.Request.ToolName, input: m.Request.Input,
		suggestions: m.Request.PermissionSuggestions, kind: "command",
		text: firstOf(in.Command, m.Request.DisplayName, m.Request.ToolName), reason: m.Request.Description,
	}
	switch {
	case m.Request.ToolName == "ExitPlanMode":
		var plan struct {
			Plan string `json:"plan"`
		}
		_ = json.Unmarshal(m.Request.Input, &plan)
		a.kind = "plan"
		a.text = "Ready to carry out the plan"
		a.reason = trimText(oneLine(firstOf(plan.Plan, m.Request.Description)), 220)
	case m.Request.ToolName == "AskUserQuestion":
		var ask struct {
			Questions []struct {
				Question string `json:"question"`
				Options  []struct {
					Label string `json:"label"`
				} `json:"options"`
			} `json:"questions"`
		}
		if json.Unmarshal(m.Request.Input, &ask) == nil && len(ask.Questions) > 0 {
			q := ask.Questions[0]
			a.kind = "question"
			a.question = q.Question
			a.text = firstOf(oneLine(q.Question), "Choose an option")
			a.reason = ""
			for _, opt := range q.Options {
				if lbl := strings.TrimSpace(opt.Label); lbl != "" && len(a.options) < 4 {
					a.options = append(a.options, trimText(lbl, 60))
				}
			}
		}
	case claudeFileTools[m.Request.ToolName]:
		a.kind, a.text, a.reason = "file", relPath(firstOf(in.FilePath, in.NotebookPath), cwd), ""
	}
	if len(a.input) == 0 {
		a.input = json.RawMessage(`{}`)
	}
	return a
}

func (s *session) claudeFinish(t *claudeThread, r *claudeRun, m claudeMessage) {
	now := time.Now().Unix()
	if m.IsError && !r.stopping {
		t.err = oneLine(firstOf(m.Result, strings.Join(m.Errors, "; "), "Claude couldn't finish the turn."))
		logf("Claude reported an error in session %s: %s", t.ID, t.err)
		if ans := oneLine(r.answer); ans != "" && (ans == t.err || strings.Contains(ans, t.err) || strings.Contains(t.err, ans)) {
			r.answer = ""
		}
		lower := strings.ToLower(t.err)
		if strings.Contains(lower, "authenticate") || strings.Contains(lower, "oauth") || strings.Contains(lower, "logged in") || strings.Contains(lower, "login") {
			s.claudeRecheck = true
		}
	}
	t.addTurns(r.entries(now)...)
	if window := m.ModelUsage[r.model].ContextWindow; window > 0 {
		used := r.usage.InputTokens + r.usage.CacheCreationInputTokens + r.usage.CacheReadInputTokens
		left := int(math.Round(float64(max(window-used, 0)) / float64(window) * 100))
		t.ContextLeft = &left
	}
	t.Updated = now
	r.act, r.answer, r.activity, r.approvals, r.stopping = activity{serverNames: r.act.serverNames}, "", "", nil, false
	if len(r.queue) > 0 {
		next := r.queue[0]
		r.queue = r.queue[1:]
		t.addUser(next)
		s.claudeWrite(t, r, next)
	} else {
		r.finished = true
		r.close()
	}
	s.saveClaude()
}

func (r *claudeRun) entries(now int64) []payloadTurn {
	var out []payloadTurn
	if summary := r.act.summary(); summary != "" {
		out = append(out, payloadTurn{Role: "activity", Text: summary, Items: slices.Clone(r.act.details)})
	}
	if r.answer != "" {
		out = append(out, payloadTurn{Role: "assistant", Text: r.answer, At: now})
	}
	return out
}

func (t *claudeThread) payload() payloadThread {
	p := payloadThread{
		ID: t.ID, Agent: "claude", Title: t.Title, State: "idle", Project: filepath.Base(t.Cwd), Cwd: t.Cwd,
		Model: t.Model, Effort: t.Effort, ContextLeft: t.ContextLeft, Updated: t.Updated,
		Unread: t.Updated > t.ReadAt, Origin: t.Origin, Turns: t.Turns,
	}
	if r := t.run; r != nil && !r.finished {
		p.State, p.Since, p.Activity = "active", r.since, r.activity
		p.Turns = append(slices.Clone(t.Turns), r.entries(r.since)...)
		if len(r.approvals) > 0 {
			a := r.approvals[0]
			p.State, p.Approval = "needs_you", &payloadApproval{ID: a.id, Kind: a.kind, Text: a.text, Reason: a.reason, Options: a.options}
		}
	}
	if t.err != "" {
		p.State, p.Error = "error", t.err
	}
	return p
}

// The app never stops Claude Code. Claude Code finishes and saves a running turn itself, then exits when its input
// closes.
func (s *session) detachClaude() {
	s.mu.Lock()
	s.closed = true
	var runs []*claudeRun
	for _, t := range s.claude {
		if t.run != nil {
			runs = append(runs, t.run)
		}
	}
	s.mu.Unlock()
	for _, r := range runs {
		r.close()
	}
}

func (a *activity) addClaude(name string, in claudeInput, cwd string) {
	switch name {
	case "Bash":
		a.commands++
		a.detail("Ran " + in.Command)
	case "Read":
		a.reads++
		a.detail("Read " + relPath(in.FilePath, cwd))
	case "Edit", "MultiEdit", "NotebookEdit":
		a.edits++
		a.detail("Edited " + relPath(firstOf(in.FilePath, in.NotebookPath), cwd))
	case "Write":
		a.edits++
		a.detail("Wrote " + relPath(in.FilePath, cwd))
	case "Glob", "Grep":
		a.searches++
		a.detail("Searched for " + in.Pattern)
	case "WebSearch":
		a.web++
		a.detail("Searched the web for " + in.Query)
	case "WebFetch":
		a.tools++
		a.detail("Fetched " + in.URL)
	default:
		a.tools++
		a.detail(claudeTool(name, a.serverNames))
	}
}

func describeClaude(name string, in claudeInput, serverNames map[string]string) string {
	switch name {
	case "Bash":
		cmd, _, _ := strings.Cut(in.Command, "\n")
		if cmd == "" {
			return "Running a command"
		}
		return trimText("Running "+cmd, 80)
	case "Read":
		if in.FilePath == "" {
			return "Reading a file"
		}
		return "Reading " + filepath.Base(in.FilePath)
	case "Edit", "MultiEdit", "Write", "NotebookEdit":
		if p := firstOf(in.FilePath, in.NotebookPath); p != "" {
			return "Editing " + filepath.Base(p)
		}
		return "Editing a file"
	case "Glob", "Grep":
		return "Searching"
	case "WebSearch", "WebFetch":
		return "Searching the web"
	}
	if strings.HasPrefix(name, "mcp__") {
		return claudeTool(name, serverNames)
	}
	return "Using " + name
}

func claudeTool(name string, serverNames map[string]string) string {
	if parts := strings.SplitN(name, "__", 3); len(parts) == 3 && parts[0] == "mcp" {
		return toolLine(firstOf(serverNames[parts[1]], parts[1]), parts[2])
	}
	return "Used " + name
}

func newUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

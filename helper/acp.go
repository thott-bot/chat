package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	acpPrefix       = "acp:"
	acpScanInterval = time.Minute
)

type acpSpec struct {
	id    string
	label string
	bin   string
	args  []string
}

// Native ACP (Agent Client Protocol) CLIs detected automatically on the player's computer.
var acpRegistry = []acpSpec{
	{id: "hermes", label: "Hermes", bin: "hermes", args: []string{"acp"}},
	{id: "gemini", label: "Gemini CLI", bin: "gemini", args: []string{"--acp"}},
	{id: "opencode", label: "OpenCode", bin: "opencode", args: []string{"acp"}},
	{id: "copilot", label: "Copilot CLI", bin: "copilot", args: []string{"--acp", "--stdio"}},
	{id: "goose", label: "Goose", bin: "goose", args: []string{"acp"}},
	{id: "kiro", label: "Kiro CLI", bin: "kiro-cli", args: []string{"acp"}},
	{id: "cline", label: "Cline CLI", bin: "cline", args: []string{"--acp"}},
	{id: "droid", label: "Droid", bin: "droid", args: []string{"exec", "--output-format", "acp"}},
}

func acpSpecByID(id string) (acpSpec, bool) {
	for _, spec := range acpRegistry {
		if spec.id == id {
			return spec, true
		}
	}
	return acpSpec{}, false
}

func acpAgentFromModel(model string) string {
	rest, ok := strings.CutPrefix(model, acpPrefix)
	if !ok {
		return ""
	}
	id, _, _ := strings.Cut(rest, ":")
	return id
}

func acpModelID(agentID string) string {
	return acpPrefix + agentID + ":default"
}

func anyACPInstalled(find func(string) string) bool {
	for _, spec := range acpRegistry {
		if find(spec.bin) != "" {
			return true
		}
	}
	return false
}

// acpClient speaks newline-delimited JSON-RPC 2.0 over stdio for ACP v1 agents.
type acpClient struct {
	agentProcess
	ctx context.Context

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan rpcMessage
}

func startACP(ctx context.Context, path, cwd string, args []string, onNotify func(string, json.RawMessage), onRequest func(*acpClient, json.RawMessage, string, json.RawMessage), onExit func()) (*acpClient, error) {
	c := &acpClient{ctx: ctx, pending: map[int64]chan rpcMessage{}}
	err := c.start(path, cwd, args, func(line []byte) {
		var m rpcMessage
		if json.Unmarshal(line, &m) != nil {
			return
		}
		hasID := len(m.ID) > 0 && string(m.ID) != "null"
		switch {
		case m.Method != "" && hasID:
			if onRequest != nil {
				onRequest(c, m.ID, m.Method, m.Params)
			}
		case m.Method != "":
			if onNotify != nil {
				onNotify(m.Method, m.Params)
			}
		case hasID:
			c.resolve(m)
		}
	}, onExit)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func (c *acpClient) resolve(m rpcMessage) {
	id, err := strconv.ParseInt(strings.Trim(string(m.ID), `"`), 10, 64)
	if err != nil {
		return
	}
	c.mu.Lock()
	ch := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if ch != nil {
		ch <- m
	}
}

func (c *acpClient) call(ctx context.Context, method string, params, result any, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan rpcMessage, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	if err := c.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return err
	}
	var timer <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timer = t.C
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return c.ctx.Err()
	case m := <-ch:
		if m.Error != nil {
			return m.Error
		}
		if result != nil && len(m.Result) > 0 {
			return json.Unmarshal(m.Result, result)
		}
		return nil
	case <-timer:
		return fmt.Errorf("%s timed out", method)
	case <-c.done:
		return errors.New("agent stopped")
	}
}

func (c *acpClient) notify(method string, params any) error {
	return c.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (c *acpClient) respond(id json.RawMessage, result any) error {
	return c.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (c *acpClient) respondError(id json.RawMessage, code int64, message string) error {
	return c.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": rpcError{Code: code, Message: message}})
}

type acpThread struct {
	ID        string        `json:"id"`
	Agent     string        `json:"agent"`
	SessionID string        `json:"sessionId,omitempty"`
	Title     string        `json:"title"`
	Cwd       string        `json:"cwd"`
	Model     string        `json:"model"`
	Updated   int64         `json:"updated"`
	ReadAt    int64         `json:"readAt"`
	Origin    string        `json:"origin,omitempty"`
	Turns     []payloadTurn `json:"turns"`

	run *acpRun `json:"-"`
	err string  `json:"-"`
}

type acpApproval struct {
	id            string
	rpcID         json.RawMessage
	kind          string
	text          string
	reason        string
	allowID       string
	allowAlwaysID string
	rejectID      string
	responded     bool
}

type acpRun struct {
	client   *acpClient
	cancel   context.CancelFunc
	loading  bool
	since    int64
	activity string
	answer   strings.Builder
	act      activity
	tools    map[string]bool
	approval *acpApproval
	queue    []packet
	busy     bool
}

func (t *acpThread) payload() payloadThread {
	state := "idle"
	if t.run != nil && t.run.busy {
		state = "active"
		if t.run.approval != nil {
			state = "needs_you"
		}
	} else if t.err != "" {
		state = "error"
	}
	turns := slices.Clone(t.Turns)
	if t.run != nil && t.run.busy {
		if summary := t.run.act.summary(); summary != "" {
			turns = append(turns, payloadTurn{Role: "activity", Text: summary, Items: slices.Clone(t.run.act.details)})
		}
		if text := strings.TrimSpace(t.run.answer.String()); text != "" {
			turns = append(turns, payloadTurn{Role: "assistant", Text: text, At: time.Now().Unix()})
		}
	}
	p := payloadThread{
		ID: t.ID, Agent: t.Agent, Title: t.Title, State: state,
		Project: filepath.Base(t.Cwd), Cwd: t.Cwd, Model: t.Model,
		Updated: t.Updated, Unread: t.Updated > t.ReadAt, Origin: t.Origin,
		Turns: turns, Error: t.err,
	}
	if t.run != nil && t.run.busy {
		p.Since = t.run.since
		p.Activity = firstOf(t.run.activity, "Working")
		if a := t.run.approval; a != nil {
			p.Approval = &payloadApproval{ID: a.id, Kind: a.kind, Text: a.text, Reason: a.reason}
		}
	}
	return p
}

func (s *session) loadACP(path string) {
	s.mu.Lock()
	s.acpFile = path
	s.mu.Unlock()
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var list []*acpThread
	if err != nil || json.Unmarshal(data, &list) != nil {
		return
	}
	s.mu.Lock()
	for _, t := range list {
		if t != nil && t.ID != "" && t.Agent != "" {
			s.acp[t.ID] = t
		}
	}
	s.dirty = true
	s.mu.Unlock()
}

func (s *session) saveACP() {
	if s.acpFile == "" {
		return
	}
	list := s.acpThreads()
	if len(list) > maxThreads {
		list = list[:maxThreads]
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.acpFile), 0o700)
	_ = writeFileAtomic(s.acpFile, append(data, '\n'))
	_ = os.Chmod(s.acpFile, 0o600)
}

func (s *session) acpThreads() []*acpThread {
	return slices.SortedFunc(maps.Values(s.acp), func(a, b *acpThread) int { return cmp.Compare(b.Updated, a.Updated) })
}

func (s *session) superviseACP(now time.Time) {
	if s.acpChecked && now.Before(s.nextACP) {
		return
	}
	s.nextACP = now.Add(acpScanInterval)
	found := map[string]string{}
	for _, spec := range acpRegistry {
		if path := s.findAgent(spec.bin); path != "" {
			found[spec.id] = path
		}
	}
	s.mu.Lock()
	changed := !s.acpChecked || !maps.Equal(s.acpPaths, found)
	s.acpPaths = found
	s.acpChecked = true
	if changed {
		s.dirty = true
	}
	s.mu.Unlock()
}

func (s *session) acpModels(hasDefault bool) []payloadModel {
	var models []payloadModel
	for _, spec := range acpRegistry {
		if s.acpPaths[spec.id] == "" {
			continue
		}
		isDef := !hasDefault && len(models) == 0
		models = append(models, payloadModel{
			ID:      acpModelID(spec.id),
			Label:   spec.label,
			Default: isDef,
		})
	}
	return models
}

func (s *session) forACP(p packet) bool {
	if p.Type == "create" {
		return strings.HasPrefix(p.Model, acpPrefix)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return p.Thread != "" && s.acp[p.Thread] != nil
}

func (s *session) handleACP(p packet) {
	s.mu.Lock()
	start := s.applyACPPacket(p)
	s.dirty = true
	s.mu.Unlock()
	s.poke()
	if start != nil {
		go start()
	}
}

func (s *session) applyACPPacket(p packet) func() {
	switch p.Type {
	case "create":
		agentID := acpAgentFromModel(p.Model)
		if agentID == "" {
			return nil
		}
		id := newUUID()
		title, _, _ := strings.Cut(strings.TrimSpace(p.Text), "\n")
		t := &acpThread{
			ID: id, Agent: agentID, Title: trimText(title, 120),
			Cwd: p.Cwd, Model: p.Model, Updated: time.Now().Unix(), ReadAt: time.Now().Unix(),
			Origin: fmt.Sprintf("%s:%d", p.Session, int64(p.Seq)),
		}
		s.acp[id] = t
		s.saveACP()
		return s.acpSendLocked(t, p, false)
	case "reply":
		t := s.acp[p.Thread]
		if t == nil {
			return nil
		}
		return s.acpSendLocked(t, p, false)
	case "read":
		if t := s.acp[p.Thread]; t != nil {
			t.ReadAt = t.Updated
			s.saveACP()
		}
		return nil
	case "rename":
		t := s.acp[p.Thread]
		title, _, _ := strings.Cut(strings.TrimSpace(p.Text+p.Title), "\n")
		title = strings.TrimSpace(title)
		if t != nil && title != "" {
			t.Title = trimText(title, 120)
			s.saveACP()
		}
		return nil
	case "approve", "deny":
		t := s.acp[p.Thread]
		if t == nil || t.run == nil || t.run.approval == nil {
			return nil
		}
		a := t.run.approval
		if p.Approval == "" || a.id != p.Approval {
			return nil
		}
		t.run.approval = nil
		a.responded = true
		optID := a.rejectID
		if p.Type == "approve" {
			if p.Always && a.allowAlwaysID != "" {
				optID = a.allowAlwaysID
			} else {
				optID = firstOf(a.allowID, a.allowAlwaysID)
			}
		}
		client := t.run.client
		rpcID := a.rpcID
		return func() {
			if client == nil {
				return
			}
			if optID != "" {
				_ = client.respond(rpcID, map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": optID}})
			} else {
				_ = client.respond(rpcID, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
			}
		}
	case "stop":
		t := s.acp[p.Thread]
		if t == nil || t.run == nil || !t.run.busy {
			return nil
		}
		r := t.run
		r.queue = nil
		var pendingRPC json.RawMessage
		if r.approval != nil {
			pendingRPC = r.approval.rpcID
			r.approval = nil
		}
		client, sid := r.client, t.SessionID
		return func() {
			if client == nil {
				return
			}
			if len(pendingRPC) > 0 {
				_ = client.respond(pendingRPC, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
			}
			if sid != "" {
				_ = client.notify("session/cancel", map[string]any{"sessionId": sid})
			}
		}
	}
	return nil
}

func (s *session) acpSendLocked(t *acpThread, p packet, fromQueue bool) func() {
	t.err = ""
	if !fromQueue {
		t.Turns = append(t.Turns, payloadTurn{
			Role: "user", Text: p.Text, At: int64(p.At), Context: p.ContextText != "",
		})
	}
	t.Updated = time.Now().Unix()
	t.ReadAt = t.Updated
	if t.run != nil && t.run.busy {
		t.run.queue = append(t.run.queue, p)
		s.saveACP()
		return nil
	}
	spec, ok := acpSpecByID(t.Agent)
	path := s.acpPaths[t.Agent]
	if !ok || path == "" {
		t.err = fmt.Sprintf("%s isn't installed on this computer.", firstOf(spec.label, t.Agent))
		s.saveACP()
		return nil
	}
	r := t.run
	if r == nil {
		r = &acpRun{tools: map[string]bool{}}
		t.run = r
	}
	r.busy = true
	r.since = time.Now().Unix()
	r.activity = "Working"
	r.answer.Reset()
	r.act = activity{}
	r.tools = map[string]bool{}
	r.approval = nil
	s.saveACP()
	promptText := prompt(p)
	return func() {
		s.runACPTurn(t, r, spec, path, promptText)
	}
}

func (s *session) runACPTurn(t *acpThread, r *acpRun, spec acpSpec, path, promptText string) {
	ctx, cancel := context.WithCancel(s.ctx)
	s.mu.Lock()
	r.cancel = cancel
	client := r.client
	sid := t.SessionID
	cwd := t.Cwd
	s.mu.Unlock()

	if client == nil {
		if cwd != "" {
			if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
				s.finishACPTurn(t, r, "That project folder no longer exists. Pick another project.")
				return
			}
		}
		var err error
		client, err = startACP(ctx, path, cwd, spec.args,
			func(method string, params json.RawMessage) { s.acpNotify(t, r, method, params) },
			func(c *acpClient, id json.RawMessage, method string, params json.RawMessage) { s.acpRequest(t, r, c, id, method, params) },
			func() { s.acpExited(t, r) },
		)
		if err != nil {
			s.finishACPTurn(t, r, fmt.Sprintf("Couldn't start %s: %s", spec.label, oneLine(err.Error())))
			return
		}
		var initResp struct {
			AgentCapabilities struct {
				LoadSession bool `json:"loadSession"`
			} `json:"agentCapabilities"`
		}
		err = client.call(ctx, "initialize", map[string]any{
			"protocolVersion":    1,
			"clientCapabilities": map[string]any{},
			"clientInfo":         map[string]any{"name": "thott.bot", "version": version},
		}, &initResp, 30*time.Second)
		if err != nil {
			client.close()
			s.finishACPTurn(t, r, fmt.Sprintf("%s didn't initialize: %s", spec.label, oneLine(err.Error())))
			return
		}
		s.mu.Lock()
		r.client = client
		s.mu.Unlock()

		loaded := false
		if sid != "" && initResp.AgentCapabilities.LoadSession {
			s.mu.Lock()
			r.loading = true
			s.mu.Unlock()
			err = client.call(ctx, "session/load", map[string]any{
				"sessionId": sid, "cwd": cwd, "mcpServers": []any{},
			}, nil, 30*time.Second)
			s.mu.Lock()
			r.loading = false
			s.mu.Unlock()
			loaded = err == nil
		}
		if !loaded {
			var sessResp struct {
				SessionID string `json:"sessionId"`
			}
			err = client.call(ctx, "session/new", map[string]any{
				"cwd": cwd, "mcpServers": []any{},
			}, &sessResp, 30*time.Second)
			if err != nil || sessResp.SessionID == "" {
				client.close()
				s.mu.Lock()
				r.client = nil
				s.mu.Unlock()
				msg := "couldn't create session"
				if err != nil {
					msg = oneLine(err.Error())
				}
				s.finishACPTurn(t, r, fmt.Sprintf("%s: %s", spec.label, msg))
				return
			}
			sid = sessResp.SessionID
			s.mu.Lock()
			t.SessionID = sid
			s.saveACP()
			s.mu.Unlock()
		}
	}

	var promptResp struct {
		StopReason string `json:"stopReason"`
	}
	err := client.call(ctx, "session/prompt", map[string]any{
		"sessionId": sid,
		"prompt":    []map[string]any{{"type": "text", "text": promptText}},
	}, &promptResp, 0)
	if err != nil {
		s.finishACPTurn(t, r, oneLine(err.Error()))
		return
	}
	if promptResp.StopReason == "cancelled" {
		s.finishACPTurn(t, r, "You stopped it. Reply to start again.")
		return
	}
	s.finishACPTurn(t, r, "")
}

func (s *session) acpNotify(t *acpThread, r *acpRun, method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	var env struct {
		Update struct {
			Kind       string          `json:"sessionUpdate"`
			ToolCallID string          `json:"toolCallId"`
			Title      string          `json:"title"`
			ToolKind   string          `json:"kind"`
			Status     string          `json:"status"`
			Content    json.RawMessage `json:"content"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &env) != nil {
		return
	}
	s.mu.Lock()
	if r.loading || !r.busy {
		s.mu.Unlock()
		return
	}
	u := env.Update
	switch u.Kind {
	case "agent_message_chunk":
		var chunk struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(u.Content, &chunk) == nil && chunk.Text != "" {
			r.answer.WriteString(chunk.Text)
			r.activity = "Writing"
			s.dirty = true
		}
	case "agent_thought_chunk":
		r.activity = "Thinking"
		s.dirty = true
	case "tool_call", "tool_call_update":
		title := trimText(oneLine(u.Title), 80)
		if u.ToolCallID != "" && !r.tools[u.ToolCallID] {
			r.tools[u.ToolCallID] = true
			detailTitle := firstOf(title, "tool")
			switch u.ToolKind {
			case "read":
				r.act.reads++
				r.act.detail("Read " + detailTitle)
			case "edit", "delete":
				r.act.edits++
				r.act.detail("Edited " + detailTitle)
			case "search":
				r.act.searches++
				r.act.detail("Searched " + detailTitle)
			case "execute":
				r.act.commands++
				r.act.detail("Ran " + detailTitle)
			default:
				r.act.tools++
				r.act.detail(detailTitle)
			}
		}
		if u.Status == "completed" || u.Status == "failed" {
			r.activity = ""
			s.dirty = true
		} else if title != "" {
			r.activity = title
			s.dirty = true
		}
	}
	s.mu.Unlock()
}

func (s *session) acpRequest(t *acpThread, r *acpRun, c *acpClient, id json.RawMessage, method string, params json.RawMessage) {
	if method != "session/request_permission" {
		_ = c.respondError(id, -32601, "method not supported")
		return
	}
	var req struct {
		ToolCall struct {
			ToolCallID string          `json:"toolCallId"`
			Title      string          `json:"title"`
			Kind       string          `json:"kind"`
			RawInput   json.RawMessage `json:"rawInput"`
		} `json:"toolCall"`
		Options []struct {
			OptionID string `json:"optionId"`
			Name     string `json:"name"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if json.Unmarshal(params, &req) != nil {
		_ = c.respond(id, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
		return
	}
	allowID, allowAlwaysID, rejectID := "", "", ""
	for _, opt := range req.Options {
		switch opt.Kind {
		case "allow_once":
			allowID = opt.OptionID
		case "allow_always":
			allowAlwaysID = opt.OptionID
		case "reject_once":
			rejectID = opt.OptionID
		case "reject_always":
			if rejectID == "" {
				rejectID = opt.OptionID
			}
		}
	}
	kind := "command"
	if req.ToolCall.Kind == "edit" || req.ToolCall.Kind == "delete" {
		kind = "file"
	}
	text := firstOf(oneLine(req.ToolCall.Title), oneLine(string(req.ToolCall.RawInput)), "Run tool")
	ap := &acpApproval{
		id: firstOf(req.ToolCall.ToolCallID, newUUID()), rpcID: id,
		kind: kind, text: text, allowID: allowID, allowAlwaysID: allowAlwaysID, rejectID: rejectID,
	}
	s.mu.Lock()
	var prevRPC json.RawMessage
	if r.approval != nil && !r.approval.responded {
		prevRPC = r.approval.rpcID
	}
	client := r.client
	r.approval = ap
	r.activity = "Waiting for approval"
	s.dirty = true
	s.mu.Unlock()
	if client != nil && len(prevRPC) > 0 {
		_ = client.respond(prevRPC, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
	}
	s.poke()
}

func (s *session) acpExited(t *acpThread, r *acpRun) {
	s.mu.Lock()
	if t.run == r {
		r.client = nil
	}
	s.mu.Unlock()
}

func (s *session) finishACPTurn(t *acpThread, r *acpRun, errMsg string) {
	s.mu.Lock()
	if !r.busy {
		s.mu.Unlock()
		return
	}
	now := time.Now().Unix()
	if summary := r.act.summary(); summary != "" {
		t.Turns = append(t.Turns, payloadTurn{Role: "activity", Text: summary, Items: slices.Clone(r.act.details)})
	}
	if text := strings.TrimSpace(r.answer.String()); text != "" {
		t.Turns = append(t.Turns, payloadTurn{Role: "assistant", Text: text, At: now})
	}
	t.Updated = now
	if errMsg != "" {
		t.err = errMsg
	} else {
		t.err = ""
	}
	r.busy = false
	r.approval = nil
	var next func()
	if errMsg != "" {
		r.queue = nil
	} else if len(r.queue) > 0 {
		pkt := r.queue[0]
		r.queue = r.queue[1:]
		next = s.acpSendLocked(t, pkt, true)
	}
	s.saveACP()
	s.dirty = true
	s.mu.Unlock()
	s.poke()
	if next != nil {
		go next()
	}
}

func (s *session) detachACP() {
	s.mu.Lock()
	var clients []*acpClient
	for _, t := range s.acp {
		if t.run != nil {
			if t.run.cancel != nil {
				t.run.cancel()
			}
			if t.run.client != nil {
				clients = append(clients, t.run.client)
				t.run.client = nil
			}
			t.run.busy = false
		}
	}
	s.mu.Unlock()
	for _, c := range clients {
		c.close()
	}
}

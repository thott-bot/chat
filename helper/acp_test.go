package main

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fakeACP() {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	enc := json.NewEncoder(os.Stdout)
	send := func(v any) { _ = enc.Encode(v) }

	var pendingPromptID json.RawMessage
	var pendingPermID int64

	for sc.Scan() {
		var m rpcMessage
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if m.Method == "" && len(m.ID) > 0 {
			// Response to our permission request.
			var res struct {
				Outcome struct {
					Outcome  string `json:"outcome"`
					OptionID string `json:"optionId"`
				} `json:"outcome"`
			}
			_ = json.Unmarshal(m.Result, &res)
			if len(pendingPromptID) > 0 {
				if res.Outcome.Outcome == "cancelled" {
					send(map[string]any{"jsonrpc": "2.0", "id": pendingPromptID, "result": map[string]any{"stopReason": "cancelled"}})
				} else if res.Outcome.OptionID == "allow-1" {
					send(map[string]any{
						"jsonrpc": "2.0", "method": "session/update",
						"params": map[string]any{
							"sessionId": "acp-sess-1",
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "Approved and ran cleanly."},
							},
						},
					})
					send(map[string]any{"jsonrpc": "2.0", "id": pendingPromptID, "result": map[string]any{"stopReason": "end_turn"}})
				} else {
					send(map[string]any{
						"jsonrpc": "2.0", "method": "session/update",
						"params": map[string]any{
							"sessionId": "acp-sess-1",
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "Okay, skipped."},
							},
						},
					})
					send(map[string]any{"jsonrpc": "2.0", "id": pendingPromptID, "result": map[string]any{"stopReason": "end_turn"}})
				}
				pendingPromptID = nil
			}
			continue
		}
		switch m.Method {
		case "initialize":
			send(map[string]any{
				"jsonrpc": "2.0", "id": m.ID,
				"result": map[string]any{
					"protocolVersion":   1,
					"agentCapabilities": map[string]any{"loadSession": true},
					"agentInfo":         map[string]any{"name": "hermes", "version": "1.0.0"},
				},
			})
		case "session/new":
			send(map[string]any{
				"jsonrpc": "2.0", "id": m.ID,
				"result":  map[string]any{"sessionId": "acp-sess-1"},
			})
		case "session/prompt":
			var p struct {
				Prompt []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			}
			_ = json.Unmarshal(m.Params, &p)
			text := ""
			if len(p.Prompt) > 0 {
				text = p.Prompt[0].Text
			}
			if strings.Contains(text, "APPROVE") || strings.Contains(text, "STOP") {
				pendingPromptID = append(json.RawMessage(nil), m.ID...)
				pendingPermID++
				send(map[string]any{
					"jsonrpc": "2.0", "id": pendingPermID, "method": "session/request_permission",
					"params": map[string]any{
						"sessionId": "acp-sess-1",
						"toolCall":  map[string]any{"toolCallId": "tc-1", "title": "luacheck Foo.lua", "kind": "execute"},
						"options": []map[string]any{
							{"optionId": "allow-1", "name": "Allow once", "kind": "allow_once"},
							{"optionId": "reject-1", "name": "Reject", "kind": "reject_once"},
						},
					},
				})
				continue
			}
			send(map[string]any{
				"jsonrpc": "2.0", "method": "session/update",
				"params": map[string]any{
					"sessionId": "acp-sess-1",
					"update":    map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc-read", "title": "Bags.lua", "kind": "read", "status": "completed"},
				},
			})
			send(map[string]any{
				"jsonrpc": "2.0", "method": "session/update",
				"params": map[string]any{
					"sessionId": "acp-sess-1",
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "Hello from Hermes ACP!"},
					},
				},
			})
			send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"stopReason": "end_turn"}})
		case "session/cancel":
			if len(pendingPromptID) > 0 {
				send(map[string]any{"jsonrpc": "2.0", "id": pendingPromptID, "result": map[string]any{"stopReason": "cancelled"}})
				pendingPromptID = nil
			}
		}
	}
}

func TestACPConversationApprovalsAndCancel(t *testing.T) {
	fake, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("THOTT_BOT_CHAT_TEST_MODE", "acp")

	dir := t.TempDir()
	s := newSession("", map[string]string{}, func() {})
	s.codex = "missing"
	s.claudeChecked = true
	s.findAgent = func(bin string) string {
		if bin == "hermes" {
			return fake
		}
		return ""
	}
	s.loadACP(filepath.Join(dir, "acp-threads.json"))
	s.superviseACP(time.Now())
	t.Cleanup(s.detachACP)

	models := s.offeredModels()
	if len(models) != 1 || models[0].ID != "acp:hermes:default" || !models[0].Default {
		t.Fatalf("offeredModels = %+v", models)
	}
	if p := s.payload(); p.Note != "" {
		t.Fatalf("expected empty note when ACP agent is installed, got %q", p.Note)
	}

	home, _ := os.UserHomeDir()
	send := func(seq int, p packet) {
		p.Session, p.Seq, p.At = "s1", float64(seq), float64(time.Now().Unix())
		s.receive(p)
		s.drain(time.Now())
	}
	wait := func(desc string, ok func(payload) bool) payload {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			s.mu.Lock()
			p := s.payload()
			s.mu.Unlock()
			if ok(p) {
				return p
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", desc)
		return payload{}
	}

	// 1. Create a Hermes ACP conversation and verify tool activity + reply.
	send(1, packet{Type: "create", Text: "Check my bags", Cwd: home, Model: "acp:hermes:default"})
	p := wait("Hermes reply", func(p payload) bool {
		return len(p.Threads) == 1 && p.Threads[0].State == "idle" && len(p.Threads[0].Turns) >= 3
	})
	th := p.Threads[0]
	if th.Agent != "hermes" || th.Turns[len(th.Turns)-1].Text != "Hello from Hermes ACP!" {
		t.Fatalf("unexpected thread: %+v", th)
	}

	// 2. Approval request -> player approves -> turn completes.
	send(2, packet{Type: "reply", Thread: th.ID, Text: "Please APPROVE this check"})
	p = wait("approval prompt", func(p payload) bool {
		return len(p.Threads) == 1 && p.Threads[0].State == "needs_you" && p.Threads[0].Approval != nil
	})
	send(3, packet{Type: "approve", Thread: th.ID, Approval: p.Threads[0].Approval.ID})
	p = wait("approved reply", func(p payload) bool {
		return len(p.Threads) == 1 && p.Threads[0].State == "idle" && strings.Contains(p.Threads[0].Turns[len(p.Threads[0].Turns)-1].Text, "Approved")
	})

	// 3. Stop during pending approval cancels cleanly without deadlock.
	send(4, packet{Type: "reply", Thread: th.ID, Text: "Trigger STOP while approving"})
	wait("second approval prompt", func(p payload) bool {
		return len(p.Threads) == 1 && p.Threads[0].State == "needs_you"
	})
	send(5, packet{Type: "stop", Thread: th.ID})
	wait("cancelled turn", func(p payload) bool {
		return len(p.Threads) == 1 && p.Threads[0].State == "error" && strings.Contains(p.Threads[0].Error, "stopped")
	})

	// 4. Rename persists locally.
	send(6, packet{Type: "rename", Thread: th.ID, Title: "Bag check"})
	s.mu.Lock()
	renamed := s.payload().Threads[0].Title
	s.mu.Unlock()
	if renamed != "Bag check" {
		t.Fatalf("rename failed: got %q", renamed)
	}
}

func TestClaudePlanAndQuestionApprovalParsing(t *testing.T) {
	var planMsg claudeMessage
	planMsg.RequestID = "req-plan"
	planMsg.Request.ToolName = "ExitPlanMode"
	planMsg.Request.Input = json.RawMessage(`{"plan":"Step 1: fix tooltip\nStep 2: add tests"}`)
	ap := claudeApprovalFor(planMsg, "/tmp")
	if ap.kind != "plan" || !strings.Contains(ap.reason, "Step 1: fix tooltip") {
		t.Fatalf("unexpected plan approval: %+v", ap)
	}

	var qMsg claudeMessage
	qMsg.RequestID = "req-q"
	qMsg.Request.ToolName = "AskUserQuestion"
	qMsg.Request.Input = json.RawMessage(`{"questions":[{"question":"Which layout?","options":[{"label":"Compact"},{"label":"Full"}]}]}`)
	aq := claudeApprovalFor(qMsg, "/tmp")
	if aq.kind != "question" || aq.text != "Which layout?" || len(aq.options) != 2 || aq.options[0] != "Compact" || aq.options[1] != "Full" {
		t.Fatalf("unexpected question approval: %+v", aq)
	}
}

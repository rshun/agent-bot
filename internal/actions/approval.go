package actions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ApprovalURLEnv carries the loopback approval endpoint URL to hooks and risk shims during a turn.
const ApprovalURLEnv = "AGENTBOT_APPROVAL_URL"

// ApprovalRequest describes a high-risk command or out-of-scope file write intercepted mid-turn.
type ApprovalRequest struct {
	Kind    string `json:"kind"`              // "shell" or "file_write"
	Rule    string `json:"rule"`              // stable rule slug, e.g. "git_push", "file_delete", "out_of_scope_write"
	Summary string `json:"summary"`           // concise human-readable description
	Command string `json:"command,omitempty"` // command line when Kind == "shell"
	Target  string `json:"target,omitempty"`  // target path when Kind == "file_write"
}

// ApprovalDecision is the user's in-chat approval outcome.
type ApprovalDecision struct {
	Allowed bool   `json:"allowed"`
	Scope   string `json:"scope,omitempty"`  // "once", "session", or "deny"
	Reason  string `json:"reason,omitempty"` // denial or timeout reason
}

// SetIdleSuspender registers the active CLI watchdog's SuspendIdle callback for this turn.
func (t *Turn) SetIdleSuspender(fn func() func()) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.idleSuspender = fn
	t.mu.Unlock()
}

// SuspendIdle pauses the turn's CLI inactivity watchdog while waiting for human approval.
func (t *Turn) SuspendIdle() func() {
	if t == nil {
		return func() {}
	}
	t.mu.Lock()
	fn := t.idleSuspender
	t.mu.Unlock()
	if fn == nil {
		return func() {}
	}
	return fn()
}

// ApprovalURL returns the local HTTP URL where hooks and shims submit approval requests.
func (s *Server) ApprovalURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/approval/request", s.Port())
}

// ApprovalEnv returns the KEY=VALUE environment entry for ApprovalURL.
func (s *Server) ApprovalEnv() string {
	return ApprovalURLEnv + "=" + s.ApprovalURL()
}

func (s *Server) serveApproval(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	var turn *Turn
	if ok {
		turn = s.lookup(token)
	}
	if turn == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var req ApprovalRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if turn.Approve == nil {
		_ = json.NewEncoder(w).Encode(ApprovalDecision{
			Allowed: false,
			Scope:   "deny",
			Reason:  "Unattended run does not permit interactive high-risk operations.",
		})
		return
	}
	resume := turn.SuspendIdle()
	defer resume()

	dec, err := turn.Approve(r.Context(), req)
	if err != nil {
		_ = json.NewEncoder(w).Encode(ApprovalDecision{
			Allowed: false,
			Scope:   "deny",
			Reason:  "Approval cancelled or timed out.",
		})
		return
	}
	_ = json.NewEncoder(w).Encode(dec)
}

func isLoopbackApprovalURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// RequestApproval submits a synchronous approval request to the local turn server
// over a direct loopback transport (ignoring HTTP_PROXY) and waits for the user's decision.
func RequestApproval(ctx context.Context, approvalURL, token string, req ApprovalRequest) (ApprovalDecision, error) {
	if !isLoopbackApprovalURL(approvalURL) {
		return ApprovalDecision{}, errors.New("refusing non-loopback approval URL")
	}
	if strings.TrimSpace(token) == "" {
		return ApprovalDecision{}, errors.New("missing turn token")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return ApprovalDecision{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, approvalURL, bytes.NewReader(payload))
	if err != nil {
		return ApprovalDecision{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))

	client := &http.Client{
		Timeout:   4 * time.Minute,
		Transport: &http.Transport{Proxy: nil},
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return ApprovalDecision{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ApprovalDecision{}, fmt.Errorf("approval endpoint returned HTTP %d", resp.StatusCode)
	}
	var dec ApprovalDecision
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<10)).Decode(&dec); err != nil {
		return ApprovalDecision{}, err
	}
	return dec, nil
}

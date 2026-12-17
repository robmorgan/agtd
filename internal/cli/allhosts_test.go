package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agtd.sh/internal/protocol"
	"agtd.sh/internal/session"
)

func TestSessionListWithHosts(t *testing.T) {
	now := time.Now().UTC()
	summary := "waiting for input"
	sessions := []session.Record{
		{SessionID: "quiet", Status: session.StatusRunning, Attention: session.AttentionInfo, Cwd: "/w", CreatedAt: now, UpdatedAt: now},
		{SessionID: "needy", Status: session.StatusRunning, Attention: session.AttentionAction, AttentionSummary: &summary, AttentionAt: &now, Cwd: "/w", CreatedAt: now, UpdatedAt: now},
	}
	lines := renderSessionList(sessions, []string{"local", "devbox"}, 140, now)
	if !strings.Contains(lines[0], "HOST") {
		t.Fatalf("no HOST column: %q", lines[0])
	}
	// The session needing action sorts first and keeps its own host.
	if !strings.Contains(lines[1], "devbox") || !strings.Contains(lines[1], "needy") || !strings.Contains(lines[2], "local") || !strings.Contains(lines[2], "quiet") {
		t.Fatalf("rows:\n%s", strings.Join(lines, "\n"))
	}
	// Without hosts the list is unchanged.
	if plain := renderSessionList(sessions, nil, 140, now); strings.Contains(plain[0], "HOST") || plain[0] != renderSessionListLines(sessions, 140, now)[0] {
		t.Fatalf("plain list: %q", plain[0])
	}
}

func TestSessionsJSON(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	w := &protocol.Welcome{DaemonID: "SHA256:k"}
	var out bytes.Buffer
	err := writeSessionsJSON(&out, []hostSession{
		{host: "", welcome: w, rec: session.Record{SessionID: "a", UID: "u1", Agent: "sh", Status: session.StatusRunning, Attention: session.AttentionInfo, CreatedAt: now}},
		{host: "devbox", welcome: &protocol.Welcome{}, rec: session.Record{SessionID: "b", UID: "u2", Agent: "sh", Status: session.StatusExited, Attention: session.AttentionInfo, CreatedAt: now}},
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var first, second sessionJSON
	json.Unmarshal([]byte(lines[0]), &first)
	json.Unmarshal([]byte(lines[1]), &second)
	if first.Host != "local" || first.Address != "a" || first.GlobalID != "SHA256:k/u1" {
		t.Fatalf("first = %+v", first)
	}
	// A daemon without an id has no global id to give.
	if second.Address != "devbox/b" || second.GlobalID != "" || second.Status != "exited" {
		t.Fatalf("second = %+v", second)
	}
}

func TestStatusJSON(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	str := func(s string) *string { return &s }
	pid, code, progress := uint32(42), int32(3), 60
	rec := session.Record{
		SessionID: "demo", UID: "u1", Agent: "claude", Model: str("opus"), Status: session.StatusRunning,
		Activity: session.Activity("blocked"), Attention: session.AttentionInfo, Cwd: "/srv/repo",
		CreatedAt: now, UpdatedAt: now.Add(time.Minute), LastOutputAt: &now, AttentionAt: &now,
		Foreground: str("claude"), Title: str("a \x1b[31mtitle"), WorkerPID: &pid, AgentPID: &pid, ExitCode: &code,
		Error: str("boom"), StatusApp: str("claude"), StatusProgress: &progress,
	}
	git := &session.GitState{
		Repo: true, Root: "/srv/repo", Branch: "main", Head: "abc", Base: "def", Upstream: "origin/main", Ahead: 2,
		CommitCount: 5, Commits: []session.GitCommit{{Hash: "abc", Subject: "fix", Author: "R", Time: now}},
		Files: []session.GitFile{{Path: "b.go", OldPath: "a.go", Status: session.FileRenamed, Additions: 3, Deletions: 1}},
	}
	stats := &protocol.SessionStats{
		Worker: protocol.ProcessStats{PID: 42, RSSBytes: 1 << 20, Goroutines: 9}, Agent: protocol.ProcessStats{PID: 43},
		Cols: 80, Rows: 24, OutputBytes: 1234, Terminal: &protocol.TerminalMemory{Pages: 2, ResidentBytes: 4096},
	}
	var out bytes.Buffer
	if err := writeStatusJSON(&out, hostSession{host: "devbox", welcome: &protocol.Welcome{DaemonID: "SHA256:k"}, rec: rec}, git, stats); err != nil {
		t.Fatal(err)
	}
	// One line, with no raw control bytes from the program's strings.
	if strings.Count(out.String(), "\n") != 1 || strings.Contains(out.String(), "\x1b") {
		t.Fatalf("output = %q", out.String())
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	// The fields of `agt list --json` are at the top level, with the rest.
	for key, want := range map[string]any{
		"host": "devbox", "address": "devbox/demo", "global_id": "SHA256:k/u1", "name": "demo", "status": "running",
		"activity": "blocked", "status_progress": 60.0, "model": "opus", "title": "a \x1b[31mtitle",
		"created_at": "2023-11-14T22:13:20Z", "updated_at": "2023-11-14T22:14:20Z", "last_output_at": "2023-11-14T22:13:20Z",
		"worker_pid": 42.0, "exit_code": 3.0, "error": "boom",
	} {
		if got[key] != want {
			t.Errorf("%s = %#v, want %#v", key, got[key], want)
		}
	}
	g := got["git"].(map[string]any)
	file := g["files"].([]any)[0].(map[string]any)
	if g["repo"] != true || g["branch"] != "main" || g["ahead"] != 2.0 || g["behind"] != 0.0 || g["commit_count"] != 5.0 ||
		len(g["commits"].([]any)) != 1 || file["old_path"] != "a.go" || file["status"] != "renamed" || file["additions"] != 3.0 {
		t.Errorf("git = %v", g)
	}
	s := got["stats"].(map[string]any)
	if s["cols"] != 80.0 || s["output_bytes"] != 1234.0 || s["worker"].(map[string]any)["rss_bytes"] != float64(1<<20) ||
		s["terminal_memory"].(map[string]any)["resident_bytes"] != 4096.0 {
		t.Errorf("stats = %v", s)
	}
	// The agent is not a Go process.
	if _, ok := s["agent"].(map[string]any)["goroutines"]; ok {
		t.Errorf("agent = %v", s["agent"])
	}

	// Without git state or stats the keys are absent; a directory that is
	// not a repository, or git failing, says only that; a clean
	// repository has empty lists.
	for _, tc := range []struct {
		git  *session.GitState
		want string
	}{
		{nil, ""},
		{&session.GitState{}, `"git":{"repo":false}`},
		{&session.GitState{Repo: true, Error: "git timed out"}, `"git":{"repo":false,"error":"git timed out"}`},
		{&session.GitState{Repo: true}, `"git":{"repo":true,"ahead":0,"behind":0,"commit_count":0,"commits":[],"files":[]}`},
	} {
		out.Reset()
		if err := writeStatusJSON(&out, hostSession{rec: session.Record{SessionID: "demo", CreatedAt: now}}, tc.git, nil); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), `"stats"`) || strings.Contains(out.String(), `"git"`) != (tc.want != "") || !strings.Contains(out.String(), tc.want) {
			t.Errorf("git %+v: %s", tc.git, out.String())
		}
	}
}

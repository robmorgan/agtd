package cli

import (
	"encoding/json"
	"io"
	"time"

	"agtd.sh/internal/protocol"
	"agtd.sh/internal/session"
)

// statusJSON is what `agt status --json` prints: one object, the fields of
// a line of `agt list --json` and then what only status shows. Times are
// RFC 3339 and sizes are bytes, never the rounded forms of the text
// output. Fields are only ever added, so scripts can rely on the ones
// here.
type statusJSON struct {
	sessionJSON
	Model        string     `json:"model,omitempty"`
	Foreground   string     `json:"foreground,omitempty"`
	Title        string     `json:"title,omitempty"`
	UpdatedAt    time.Time  `json:"updated_at"`
	LastOutputAt *time.Time `json:"last_output_at,omitempty"`
	AttentionAt  *time.Time `json:"attention_at,omitempty"`
	WorkerPID    *uint32    `json:"worker_pid,omitempty"`
	AgentPID     *uint32    `json:"agent_pid,omitempty"`
	ExitCode     *int32     `json:"exit_code,omitempty"`
	Error        string     `json:"error,omitempty"`
	// Git is a gitJSON, or a gitUnavailableJSON for a directory that is
	// not a repository or one git could not read. It is absent when the
	// daemon does not report git state.
	Git any `json:"git,omitempty"`
	// Stats is there with --stats, for a running session.
	Stats *sessionStatsJSON `json:"stats,omitempty"`
}

// gitUnavailableJSON is the git state of a directory that is not a
// repository (no Error) or that git could not read.
type gitUnavailableJSON struct {
	Repo  bool   `json:"repo"` // always false
	Error string `json:"error,omitempty"`
}

// gitJSON is the session.GitState of a repository.
type gitJSON struct {
	Repo        bool   `json:"repo"` // always true
	Root        string `json:"root,omitempty"`
	Branch      string `json:"branch,omitempty"`
	Detached    bool   `json:"detached,omitempty"`
	Head        string `json:"head,omitempty"`
	Base        string `json:"base,omitempty"`
	BaseBranch  string `json:"base_branch,omitempty"`
	BaseMissing bool   `json:"base_missing,omitempty"`
	Upstream    string `json:"upstream,omitempty"`
	Ahead       uint32 `json:"ahead"`
	Behind      uint32 `json:"behind"`
	// Commits are the newest of the CommitCount since the base, so there
	// may be fewer of them.
	CommitCount    uint32          `json:"commit_count"`
	Commits        []gitCommitJSON `json:"commits"`
	Files          []gitFileJSON   `json:"files"`
	FilesTruncated bool            `json:"files_truncated,omitempty"`
}

type gitCommitJSON struct {
	Hash    string    `json:"hash"`
	Subject string    `json:"subject"`
	Author  string    `json:"author"`
	Time    time.Time `json:"time"`
}

type gitFileJSON struct {
	Path      string `json:"path"`
	OldPath   string `json:"old_path,omitempty"`
	Status    string `json:"status"`
	Additions uint32 `json:"additions"`
	Deletions uint32 `json:"deletions"`
	Binary    bool   `json:"binary,omitempty"`
}

// sessionStatsJSON is a protocol.SessionStats.
type sessionStatsJSON struct {
	Worker               processStatsJSON    `json:"worker"`
	Agent                processStatsJSON    `json:"agent"`
	Cols                 uint16              `json:"cols"`
	Rows                 uint16              `json:"rows"`
	ScrollbackRows       uint64              `json:"scrollback_rows"`
	ScrollbackLimitBytes uint64              `json:"scrollback_limit_bytes"`
	Attachments          uint32              `json:"attachments"`
	OutputBytes          uint64              `json:"output_bytes"`
	OutputChunks         uint64              `json:"output_chunks"`
	DroppedOutputChunks  uint64              `json:"dropped_output_chunks"`
	Terminal             *terminalMemoryJSON `json:"terminal_memory,omitempty"`
}

// processStatsJSON is a protocol.ProcessStats. The Go runtime fields are
// there only for Go processes (workers).
type processStatsJSON struct {
	PID            uint32 `json:"pid"`
	RSSBytes       uint64 `json:"rss_bytes"`
	PrivateBytes   uint64 `json:"private_bytes"`
	CPUUserNanos   uint64 `json:"cpu_user_nanos"`
	CPUSystemNanos uint64 `json:"cpu_system_nanos"`
	Threads        uint32 `json:"threads"`
	OpenFDs        uint32 `json:"open_fds"`
	UptimeNanos    uint64 `json:"uptime_nanos"`
	Goroutines     uint32 `json:"goroutines,omitempty"`
	GoHeapBytes    uint64 `json:"go_heap_bytes,omitempty"`
	GoRuntimeBytes uint64 `json:"go_runtime_bytes,omitempty"`
}

type terminalMemoryJSON struct {
	Pages           uint64 `json:"pages"`
	CompressedPages uint64 `json:"compressed_pages"`
	ResidentBytes   uint64 `json:"resident_bytes"`
	CompressedBytes uint64 `json:"compressed_bytes"`
}

// writeStatusJSON writes `agt status --json`'s object. git and stats are
// nil for what was not asked for or could not be had.
func writeStatusJSON(w io.Writer, s hostSession, git *session.GitState, stats *protocol.SessionStats) error {
	deref := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	v := statusJSON{
		sessionJSON: newSessionJSON(s),
		Model:       deref(s.rec.Model), Foreground: deref(s.rec.Foreground), Title: deref(s.rec.Title),
		UpdatedAt: s.rec.UpdatedAt, LastOutputAt: s.rec.LastOutputAt, AttentionAt: s.rec.AttentionAt,
		WorkerPID: s.rec.WorkerPID, AgentPID: s.rec.AgentPID, ExitCode: s.rec.ExitCode,
		Error: deref(s.rec.Error),
	}
	if git != nil {
		v.Git = newGitJSON(git)
	}
	if stats != nil {
		v.Stats = newSessionStatsJSON(stats)
	}
	return json.NewEncoder(w).Encode(v)
}

func newGitJSON(st *session.GitState) any {
	if st.Error != "" || !st.Repo {
		return gitUnavailableJSON{Error: st.Error}
	}
	g := &gitJSON{
		Repo: true, Root: st.Root, Branch: st.Branch, Detached: st.Detached(), Head: st.Head,
		Base: st.Base, BaseBranch: st.BaseBranch, BaseMissing: st.BaseMissing,
		Upstream: st.Upstream, Ahead: st.Ahead, Behind: st.Behind,
		CommitCount: st.CommitCount, FilesTruncated: st.FilesTruncated,
		// Empty lists are [], not null.
		Commits: make([]gitCommitJSON, 0, len(st.Commits)),
		Files:   make([]gitFileJSON, 0, len(st.Files)),
	}
	for _, c := range st.Commits {
		g.Commits = append(g.Commits, gitCommitJSON{Hash: c.Hash, Subject: c.Subject, Author: c.Author, Time: c.Time})
	}
	for _, f := range st.Files {
		g.Files = append(g.Files, gitFileJSON{
			Path: f.Path, OldPath: f.OldPath, Status: string(f.Status),
			Additions: f.Additions, Deletions: f.Deletions, Binary: f.Binary,
		})
	}
	return g
}

func newSessionStatsJSON(s *protocol.SessionStats) *sessionStatsJSON {
	process := func(p protocol.ProcessStats) processStatsJSON {
		return processStatsJSON{
			PID: p.PID, RSSBytes: p.RSSBytes, PrivateBytes: p.PrivateBytes,
			CPUUserNanos: p.CPUUserNanos, CPUSystemNanos: p.CPUSystemNanos,
			Threads: p.Threads, OpenFDs: p.OpenFDs, UptimeNanos: p.UptimeNanos,
			Goroutines: p.Goroutines, GoHeapBytes: p.GoHeapBytes, GoRuntimeBytes: p.GoRuntimeBytes,
		}
	}
	v := &sessionStatsJSON{
		Worker: process(s.Worker), Agent: process(s.Agent), Cols: s.Cols, Rows: s.Rows,
		ScrollbackRows: s.ScrollbackRows, ScrollbackLimitBytes: s.ScrollbackLimitBytes,
		Attachments: s.Attachments, OutputBytes: s.OutputBytes, OutputChunks: s.OutputChunks,
		DroppedOutputChunks: s.DroppedOutputChunks,
	}
	if t := s.Terminal; t != nil {
		v.Terminal = &terminalMemoryJSON{
			Pages: t.Pages, CompressedPages: t.CompressedPages,
			ResidentBytes: t.ResidentBytes, CompressedBytes: t.CompressedBytes,
		}
	}
	return v
}

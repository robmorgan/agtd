package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"agtd.sh/internal/paths"
	"agtd.sh/internal/protocol"
	"agtd.sh/internal/transport"
	"agtd.sh/internal/transport/transporttest"
)

// These tests drive the real agt and agtd binaries through real PTYs.

var binDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "agt-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	binDir = dir
	for _, b := range []struct{ name, pkg, cgo string }{{"agtd", "../agtd", ""}, {"agt", ".", "0"}} {
		build := exec.Command("go", "build", "-o", filepath.Join(dir, b.name), b.pkg)
		build.Stdout, build.Stderr = os.Stderr, os.Stderr
		if b.cgo != "" {
			build.Env = append(os.Environ(), "CGO_ENABLED="+b.cgo)
		}
		if err := build.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "building %s: %v\n", b.name, err)
			os.Exit(1)
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// The CLI must build without cgo or Zig, and must never reach the daemon's
// state (state.db) itself: everything goes through the protocol.
func TestAgentStaysPureGoAndOffTheDaemonsState(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, dep := range strings.Fields(string(out)) {
		for _, banned := range []string{"internal/worker", "internal/daemon", "internal/db", "libghostty", "modernc.org/sqlite"} {
			if strings.Contains(dep, banned) {
				t.Errorf("agt depends on %s", dep)
			}
		}
	}
	build := exec.Command("go", "build", "-o", os.DevNull, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("CGO_ENABLED=0 build: %v\n%s", err, out)
	}
}

type env struct {
	t    *testing.T
	root string
	work string
	// extraEnv is added to agt's environment, and so the daemon's it
	// starts. It comes last, so it overrides.
	extraEnv []string
}

func newEnv(t *testing.T, extraConfig string) *env {
	t.Helper()
	// Unix socket paths are limited to ~104 bytes, so avoid t.TempDir().
	root, err := os.MkdirTemp("/tmp", "agcli-")
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "work")
	os.Mkdir(work, 0o755)
	config := "default_agent = \"sh\"\n\n[agents.sh]\ncommand = \"/bin/sh\"\nargs = []\n" + extraConfig
	if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, root: root, work: work}
	t.Cleanup(e.cleanup)
	return e
}

func (e *env) environ() []string {
	// An empty SHELL starts agents directly, so the tests do not run the
	// developer's rc files (worker/shell.go).
	return append(append(os.Environ(), "AGTD_DIR="+e.root, "AGTD_BIN="+filepath.Join(binDir, "agtd"), "TERM=xterm-256color", "PS1=$ ", "SHELL="), e.extraEnv...)
}

// run runs a command without a terminal and returns its output.
func (e *env) run(bin string, args ...string) (string, error) {
	cmd := exec.Command(filepath.Join(binDir, bin), args...)
	cmd.Env = e.environ()
	cmd.Dir = e.work
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (e *env) mustRun(bin string, args ...string) string {
	e.t.Helper()
	out, err := e.run(bin, args...)
	if err != nil {
		e.t.Fatalf("%s %v: %v\n%s", bin, args, err, out)
	}
	return out
}

// cleanup stops every session (their workers outlive the daemon) and then
// the daemon.
func (e *env) cleanup() {
	p := paths.FromRoot(e.root)
	if s, err := transport.DialUnix(p.Socket, time.Second); err == nil {
		s.SetDeadline(time.Now().Add(5 * time.Second))
		protocol.WriteRequest(s, &protocol.Request{ListSessions: protocol.Empty})
		if resp, _ := protocol.ReadResponse(s); resp != nil && resp.Sessions != nil {
			for _, rec := range *resp.Sessions {
				e.run("agt", "kill", "--rm", rec.SessionID)
			}
		}
		s.Close()
	}
	if s, err := transport.DialUnix(p.Socket, time.Second); err == nil {
		s.SetDeadline(time.Now().Add(5 * time.Second))
		protocol.WriteManagementRequest(s, &protocol.ManagementRequest{Shutdown: &protocol.ManagementShutdown{Force: true}})
		protocol.ReadManagementResponse(s)
		s.Close()
	}
	os.RemoveAll(e.root)
}

// term is agt running on a PTY, as it would in a terminal.
type term struct {
	t    *testing.T
	pty  *os.File
	tty  *os.File
	cmd  *exec.Cmd
	mu   sync.Mutex
	out  bytes.Buffer
	done chan struct{}
}

func (e *env) start(args ...string) *term {
	e.t.Helper()
	return e.startSized(30, 100, args...)
}

// startSized is start in a terminal of rows by cols.
func (e *env) startSized(rows, cols uint16, args ...string) *term {
	e.t.Helper()
	ptmx, tty, err := pty.Open()
	if err != nil {
		e.t.Fatal(err)
	}
	pty.Setsize(ptmx, &pty.Winsize{Rows: rows, Cols: cols})
	cmd := exec.Command(filepath.Join(binDir, "agt"), args...)
	cmd.Env = e.environ()
	cmd.Dir = e.work
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	cmd.SysProcAttr = &unix.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	tm := &term{t: e.t, pty: ptmx, tty: tty, cmd: cmd, done: make(chan struct{})}
	go func() {
		defer close(tm.done)
		buf := make([]byte, 32*1024)
		for {
			n, err := ptmx.Read(buf)
			tm.mu.Lock()
			tm.out.Write(buf[:n])
			tm.mu.Unlock()
			tm.answerQueries(buf[:n])
			if err != nil {
				return
			}
		}
	}()
	e.t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
		ptmx.Close()
		tty.Close()
	})
	return tm
}

// termColors are what this terminal answers the colour queries with.
const termColors = "dddddd/1e1e2e"

// answerQueries answers the queries a terminal would: the primary device
// attributes, and the default colours (the CLI asks for them at startup,
// and the worker answers the agent's from what the CLI reported).
func (tm *term) answerQueries(out []byte) {
	for _, q := range []struct{ query, reply string }{
		{"\x1b[c", "\x1b[?62;22c"},
		{"\x1b]10;?", "\x1b]10;rgb:dddd/dddd/dddd\x1b\\"},
		{"\x1b]11;?", "\x1b]11;rgb:1e1e/1e1e/2e2e\x1b\\"},
	} {
		for range bytes.Count(out, []byte(q.query)) {
			tm.pty.Write([]byte(q.reply))
		}
	}
}

func (tm *term) output() string {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.out.String()
}

func (tm *term) write(s string) {
	if _, err := tm.pty.Write([]byte(s)); err != nil {
		tm.t.Fatal(err)
	}
}

// expect waits for want to appear in the output after what was already
// seen at mark.
func (tm *term) expect(mark int, want string) int {
	tm.t.Helper()
	return tm.expectWithin(mark, want, 10*time.Second)
}

func (tm *term) expectWithin(mark int, want string, timeout time.Duration) int {
	tm.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		out := tm.output()
		if i := strings.Index(out[mark:], want); i >= 0 {
			return mark + i + len(want)
		}
		if time.Now().After(deadline) {
			tm.t.Fatalf("no %q in output:\n%q", want, out[mark:])
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (tm *term) mark() int { return len(tm.output()) }

// waitErr waits for agt to exit and returns how it exited.
func (tm *term) waitErr() error {
	tm.t.Helper()
	exited := make(chan error, 1)
	go func() { exited <- tm.cmd.Wait() }()
	select {
	case err := <-exited:
		return err
	case <-time.After(10 * time.Second):
		tm.t.Fatalf("agt did not exit:\n%q", tm.output())
		return nil
	}
}

// wait waits for agt to exit and checks it exited cleanly, leaving the
// terminal as it found it.
func (tm *term) wait() {
	tm.t.Helper()
	exited := make(chan error, 1)
	go func() { exited <- tm.cmd.Wait() }()
	select {
	case err := <-exited:
		if err != nil {
			tm.t.Fatalf("agt exited with %v:\n%q", err, tm.output())
		}
	case <-time.After(10 * time.Second):
		tm.t.Fatalf("agt did not exit:\n%q", tm.output())
	}
	flags, err := unix.FcntlInt(tm.tty.Fd(), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_NONBLOCK != 0 {
		tm.t.Fatalf("agt left the terminal non-blocking (flags %#x, %v)", flags, err)
	}
	// The master reports the terminal's modes; the slave may already be
	// revoked now that its session leader has exited.
	attrs, err := unix.IoctlGetTermios(int(tm.pty.Fd()), ioctlGetTermios)
	if err != nil || attrs.Lflag&unix.ICANON == 0 || attrs.Lflag&unix.ECHO == 0 {
		tm.t.Fatalf("agt left the terminal in raw mode (%+v, %v)", attrs, err)
	}
}

// detachSequence clears the screen after Ctrl-\ detaches.
const detachSequence = "\x1b[H\x1b[2J"

const restoreSequence = "\x1b[?2026l\x1b[?1049l\x1b[?9l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1005l\x1b[?1006l\x1b[?1015l\x1b[?1016l\x1b[?2004l\x1b[?1004l\x1b[<32u\x1b[>4m\x1b[?7h\x1b[m\x1b[0 q\x1b[?25h"

func TestAttachEndToEnd(t *testing.T) {
	e := newEnv(t, "")

	// agt new starts the daemon and attaches to the new session.
	tm := e.start("new", "demo")
	tm.expect(0, "\x1b]0;demo - agtd\x07")
	m := tm.expect(0, "attached to demo")
	tm.write("echo hi-$((1+2))\r")
	m = tm.expect(m, "hi-3")

	// A resize reaches the agent.
	pty.Setsize(tm.pty, &pty.Winsize{Rows: 40, Cols: 120})
	time.Sleep(200 * time.Millisecond)
	tm.write("stty size\r")
	m = tm.expect(m, "40 120")

	// Ctrl-\ detaches, puts the terminal back and says where to attach
	// again.
	tm.write("\x1c")
	tm.wait()
	if out := tm.output(); !strings.HasSuffix(out, restoreSequence+detachSequence+"detached from local/demo\r\n\x1b]0;agtd\x07\x1b]2;agtd\x07") {
		t.Fatalf("detach did not restore the terminal:\n%q", out[max(len(out)-200, 0):])
	}

	// The session outlives the client.
	if out := e.mustRun("agt", "ls"); !strings.Contains(out, "demo") || !strings.Contains(out, "●") {
		t.Fatalf("ls after detach:\n%s", out)
	}

	// Reattaching replays the screen; the kitty form of Ctrl-\ detaches.
	tm = e.start("attach", "demo")
	m = tm.expect(0, "hi-3")
	tm.write("\x1b[92;5u")
	tm.wait()

	// The overlay opens over the session and closes back to it.
	tm = e.start("attach", "demo")
	m = tm.expect(0, "attached to demo")
	m = tm.expect(m, "hi-3")
	tm.write("\x19")
	m = tm.expect(m, "Switch session")
	tm.write("\x1b[27u")
	m = tm.expect(m, "\x1b[2J\x1b[H")
	tm.write("echo after-overlay\r")
	m = tm.expect(m, "after-overlay")

	// Ctrl-] switches to the next running session.
	e.startAndDetach("two")
	tm.write("\x1d")
	m = tm.expect(m, "\x1b]0;two - agtd\x07")
	tm.write("exit\r")
	tm.expect(m, "session two finished (exit 0)")
	tm.wait()

	if out := e.mustRun("agt", "status", "two"); !strings.Contains(out, "status: exited") {
		t.Fatalf("status two:\n%s", out)
	}
	// For scripts: one JSON object, with the stats of a running session.
	var st struct {
		Host, Name, UID, Status string
		ExitCode                *int32 `json:"exit_code"`
		Git                     *struct{ Repo bool }
		Stats                   *struct{ Worker struct{ PID uint32 } }
	}
	if err := json.Unmarshal([]byte(e.mustRun("agt", "status", "--json", "--stats", "two")), &st); err != nil {
		t.Fatal(err)
	}
	if st.Host != "local" || st.Name != "two" || st.UID == "" || st.Status != "exited" || st.ExitCode == nil || *st.ExitCode != 0 || st.Git == nil || st.Stats != nil {
		t.Fatalf("status --json two: %+v", st)
	}
	if err := json.Unmarshal([]byte(e.mustRun("agt", "status", "--json", "--stats", "demo")), &st); err != nil {
		t.Fatal(err)
	}
	if st.Name != "demo" || st.Status != "running" || st.Stats == nil || st.Stats.Worker.PID == 0 {
		t.Fatalf("status --json demo: %+v", st)
	}
	if out := e.mustRun("agt", "history", "demo"); !strings.Contains(out, "after-overlay") {
		t.Fatalf("history:\n%s", out)
	}
	e.mustRun("agt", "send-input", "demo", "echo", "from-send-input\r")
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(e.mustRun("agt", "history", "demo"), "from-send-input") {
		if time.Now().After(deadline) {
			t.Fatal("send-input did not reach the session")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if out := e.mustRun("agt", "kill", "--rm", "demo"); !strings.Contains(out, "terminated session demo") || !strings.Contains(out, "removed session demo") {
		t.Fatalf("kill --rm:\n%s", out)
	}
}

// Ctrl-Y, Enter (with [attach] submit_and_switch) submits what was typed
// and moves to the session that needs attention, or stays when none does; agt send-input --compose sends a whole
// prompt with Enter.
func TestSubmitAndSwitchEndToEnd(t *testing.T) {
	e := newEnv(t, "\n[attach]\nsubmit_and_switch = true\n")
	e.startAndDetach("other")
	tm := e.start("new", "demo")
	m := tm.expect(0, "attached to demo")
	m = tm.expect(m, "$ ")
	// Nothing needs attention: Enter goes to the shell and the attachment
	// stays.
	tm.write("echo stay-$((1+1))")
	m = tm.expect(m, "stay-$((1+1))")
	tm.write("\x19")
	m = tm.expect(m, "Submit and switch")
	tm.write("\r")
	m = tm.expect(m, "stay-2")
	tm.write("echo still-$((1+2))\r")
	m = tm.expect(m, "still-3")

	// The other session asks for attention: Enter goes to this shell and
	// the attachment moves there.
	e.mustRun("agt", "send-input", "other",
		`printf '\033]7501;state=blocked:kind=permission:app=sh:msg=RGVwbG95Pw==\033\\'`+"\r")
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(e.mustRun("agt", "status", "other"), "activity: blocked") {
		if time.Now().After(deadline) {
			t.Fatal("other never needed attention")
		}
		time.Sleep(50 * time.Millisecond)
	}
	tm.write("echo go-$((2+2))")
	m = tm.expect(m, "go-$((2+2))")
	tm.write("\x19")
	m = tm.expect(m, "Submit and switch")
	tm.write("\r")
	m = tm.expect(m, "\x1b]0;other - agtd\x07")
	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(e.mustRun("agt", "history", "demo"), "go-4") {
		if time.Now().After(deadline) {
			t.Fatal("the submitted command did not run in demo")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// A whole prompt from a script, Enter included.
	e.mustRun("agt", "send-input", "--compose", "demo", "echo composed-$((3+3))")
	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(e.mustRun("agt", "history", "demo"), "composed-6") {
		if time.Now().After(deadline) {
			t.Fatal("send-input --compose did not run in demo")
		}
		time.Sleep(50 * time.Millisecond)
	}
	tm.write("\x1c")
	tm.wait()
}

// The first terminal attached owns the session's size; others are pending
// until they take it over (overlay or --take-size) or the owner leaves.
func TestSizeOwnershipEndToEnd(t *testing.T) {
	e := newEnv(t, "")
	a := e.start("new", "demo")
	ma := a.expect(0, "attached to demo")

	b := e.startSized(40, 120, "attach", "demo")
	mb := b.expect(0, "attached to demo")
	b.write("stty size\r")
	mb = b.expect(mb, "30 100")
	if out := e.mustRun("agt", "attachments", "demo"); !strings.Contains(out, "size-owner\t100x30") || !strings.Contains(out, "pending\t120x40") {
		t.Fatalf("attachments:\n%s", out)
	}

	// Ctrl-Y, r, Enter: the pending terminal takes the size over.
	b.write("\x19")
	mb = b.expect(mb, "Switch session")
	b.write("r")
	mb = b.expect(mb, "Take over size")
	b.write("\r")
	mb = b.expect(mb, "\x1b[2J\x1b[H")
	b.write("stty size\r")
	mb = b.expect(mb, "40 120")
	time.Sleep(50 * time.Millisecond)
	a.write("stty size\r")
	ma = a.expect(ma, "40 120")

	// --take-size, and the size returns to the most recently used
	// terminal (a, which typed last) once that one detaches.
	c := e.startSized(24, 80, "attach", "--take-size", "demo")
	mc := c.expect(0, "attached to demo")
	c.write("stty size\r")
	c.expect(mc, "24 80")
	c.write("\x1c")
	c.wait()
	b.write("stty size\r")
	mb = b.expect(mb, "30 100")

	// A daemon restart cuts every attachment at once; the owner keeps the
	// size when they reattach, although b typed last.
	b.write("true\r")
	time.Sleep(50 * time.Millisecond)
	e.mustRun("agt", "daemon", "restart")
	deadline := time.Now().Add(10 * time.Second)
	for out := e.mustRun("agt", "attachments", "demo"); strings.Count(out, "\n") < 2; out = e.mustRun("agt", "attachments", "demo") {
		if time.Now().After(deadline) {
			t.Fatalf("the terminals never reattached:\n%s", out)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if out := e.mustRun("agt", "attachments", "demo"); !strings.Contains(out, "size-owner\t100x30") {
		t.Fatalf("the owner lost the size over a daemon restart:\n%s", out)
	}

	// Closing the owner's terminal hands the size on.
	a.cmd.Process.Signal(unix.SIGHUP)
	a.cmd.Wait()
	deadline = time.Now().Add(10 * time.Second)
	for !strings.Contains(e.mustRun("agt", "attachments", "demo"), "size-owner\t120x40") {
		if time.Now().After(deadline) {
			t.Fatalf("b never took over:\n%s", e.mustRun("agt", "attachments", "demo"))
		}
		time.Sleep(50 * time.Millisecond)
	}
	b.write("stty size\r")
	b.expect(mb, "40 120")
	b.write("\x1c")
	b.wait()
}

// A remote owner's detach reaches the worker before agt closes its QUIC
// connection: the pending attachment takes the size at once, not after the
// 10 s the size is kept for a reattach. Closing the connection right after
// the leave used to drop it, which reads as a cut.
func TestRemoteDetachHandsTheSizeOn(t *testing.T) {
	e := newEnv(t, "")
	r := e.remoteEnv("dev")
	r.startAndDetach("demo")
	owner := e.start("attach", "dev/demo")
	owner.expect(0, "attached to demo")
	pending := r.startSized(40, 120, "attach", "demo")
	mp := pending.expect(0, "attached to demo")
	if out := r.mustRun("agt", "attachments", "demo"); !strings.Contains(out, "size-owner\t100x30") {
		t.Fatalf("attachments:\n%s", out)
	}
	owner.write("\x1c")
	owner.wait()
	deadline := time.Now().Add(3 * time.Second) // the size is kept 10 s for a reattach
	for !strings.Contains(r.mustRun("agt", "attachments", "demo"), "size-owner\t120x40") {
		if time.Now().After(deadline) {
			t.Fatalf("the pending attachment did not take the size at once:\n%s", r.mustRun("agt", "attachments", "demo"))
		}
		time.Sleep(50 * time.Millisecond)
	}
	pending.write("exit\r")
	pending.expect(mp, "session demo finished")
	pending.wait()
}

// startAndDetach creates a session and detaches from it at once.
func (e *env) startAndDetach(name string) {
	e.t.Helper()
	tm := e.start("new", name)
	tm.expect(0, "attached to "+name)
	tm.write("\x1c")
	tm.wait()
}

// remoteEnv starts a second runtime root whose daemon listens on QUIC,
// adds it to e as host name and authorizes e's key there: a separate
// daemon, so a request routed to the wrong host is caught. extraConfig is
// added to its config.toml.
func (e *env) remoteEnv(name string, extraConfig ...string) *env {
	e.t.Helper()
	probe, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		e.t.Fatal(err)
	}
	addr := probe.LocalAddr().String()
	probe.Close()
	r := newEnv(e.t, strings.Join(extraConfig, "")+"\n[remote]\nlisten = \""+addr+"\"\n")
	r.mustRun("agt", "daemon", "info") // starts it
	e.mustRun("agt", "host", "add", name, addr, "--fingerprint", strings.TrimSpace(r.mustRun("agtd", "remote", "id")))
	r.mustRun("agtd", "remote", "authorize", strings.TrimSpace(e.mustRun("agt", "remote", "id")), "test")
	return r
}

var sgrSequence = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")

// expectScreen waits for a match of pattern in the output after mark, with
// colours and cursor movement left out.
func (tm *term) expectScreen(mark int, pattern string) int {
	tm.t.Helper()
	re := regexp.MustCompile(pattern)
	deadline := time.Now().Add(10 * time.Second)
	for {
		out := tm.output()
		if re.MatchString(sgrSequence.ReplaceAllString(out[mark:], "")) {
			return len(out)
		}
		if time.Now().After(deadline) {
			tm.t.Fatalf("no %q on screen:\n%s", pattern, sgrSequence.ReplaceAllString(out[mark:], ""))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Bare agt is the inbox: sessions from this machine and from a paired host,
// the same name on both, each reached on its own daemon.
func TestInboxEndToEnd(t *testing.T) {
	e := newEnv(t, "")
	e.startAndDetach("demo")
	r := e.remoteEnv("dev")
	r.startAndDetach("demo")

	// Both rows show; dev/ narrows to dev's, and Enter attaches to it, on
	// the alternate screen, with nothing printed.
	tm := e.start()
	m := tm.expect(0, "Filter, or name a new session")
	m = tm.expectScreen(m, `demo\s+local\s+sh\s+(running|working|idle)`)
	tm.expectScreen(0, `demo\s+dev\s+sh\s+(running|working|idle)`)
	tm.write("dev/")
	m = tm.expectScreen(m, `dev/`)
	tm.write("\r")
	m = tm.expect(m, "\x1b[?1049h")
	tm.write("pwd\r")
	m = tm.expect(m, r.work)

	// A detach returns to the inbox: the attachment leaves the alternate
	// screen without clearing anything, so the inbox's block is where it
	// was, and the inbox takes keys again. The session drew on the main
	// screen (sh), then on the alternate one (as a full-screen agent).
	backToInbox := func(m int) int {
		t.Helper()
		tm.write("\x1c")
		m = tm.expect(m, "\x1b[?1049l")
		tm.write("\t")
		end := tm.expectScreen(m, `3\. remove`)
		if back := tm.output()[m:end]; strings.Contains(back, "\x1b[2J") || strings.Contains(back, "attached to") || strings.Contains(back, "ended") {
			t.Fatalf("the return to the inbox cleared or printed:\n%q", back)
		}
		tm.write("\x1b") // close the menu
		return end
	}
	m = backToInbox(m)
	tm.write("\r")
	m = tm.expect(m, "\x1b[?1049h")
	tm.write("printf '\\033[?1049hfull screen'\r")
	m = tm.expect(m, "full screen")
	m = backToInbox(m)

	// Tab, remove, confirm: dev's demo goes, and this machine's keeps
	// running. Esc clears the filter, then quits.
	tm.write("\t")
	m = tm.expectScreen(m, `3\. remove`)
	tm.write("3")
	m = tm.expectScreen(m, `Remove dev/demo\? Its working directory is kept\.`)
	// A confirmation takes Enter only once it has been on screen for
	// 500 ms (the inbox's inboxAcknowledgeAfter): read it first.
	time.Sleep(600 * time.Millisecond) // gstack-timing-ok: waits out the inbox's confirm delay, asserts no timing
	tm.write("\r")
	m = tm.expectScreen(m, `removed session dev/demo`)
	tm.write("\x1b")
	tm.write("\x1b")
	tm.wait()
	if strings.Contains(tm.output()[m:], "\x1b[?1049h") {
		t.Fatal("the inbox attached on its way out")
	}
	if out := r.mustRun("agt", "ls"); strings.Contains(out, "demo") {
		t.Fatalf("dev still has demo:\n%s", out)
	}
	if out := e.mustRun("agt", "ls"); !regexp.MustCompile(`demo\s+(running|working|idle)`).MatchString(sgrSequence.ReplaceAllString(out, "")) {
		t.Fatalf("local demo after removing dev's:\n%s", out)
	}
}

// A row's menu on another host: who is attached, take over size, the diff
// in the pager, stop, and the history of the stopped session, each on the
// row's own daemon over QUIC.
func TestInboxActionsEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	// An agent that ends on SIGTERM, as a coding agent does.
	const loop = "\n[agents.loop]\ncommand = \"/bin/sh\"\nargs = [\"-c\", \"echo ready; while :; do sleep 1; done\"]\n"
	e := newEnv(t, "")
	r := e.remoteEnv("dev", loop)
	gitIn(t, r.work, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(r.work, "README"), []byte("hello\n"), 0o644)
	gitIn(t, r.work, "add", ".")
	gitIn(t, r.work, "commit", "-q", "-m", "initial")
	other := e.start("--host", "dev", "new", "-C", r.work, "--agent", "loop", "three")
	other.expect(0, "ready")
	os.WriteFile(filepath.Join(r.work, "README"), []byte("hello\nworld\n"), 0o644)

	// The other attachment owns the size: the menu says so and offers to
	// take it, which attaches.
	tm := e.start()
	m := tm.expectScreen(0, `three\s+dev\s+loop`)
	tm.write("dev/\t")
	m = tm.expectScreen(m, `dev/three · \S+ · loop · 1 attached \(owns the size, \d+×\d+\)`)
	m = tm.expectScreen(m, `4\. take over size`)
	tm.write("4")
	m = tm.expect(m, "\x1b[?1049h")
	tm.write("\x1c")
	m = tm.expect(m, "\x1b[?1049l")
	other.write("\x1c")
	other.wait()

	// The diff opens in the pager, on the alternate screen; q goes back.
	tm.write("\t")
	m = tm.expectScreen(m, `nobody attached`)
	m = tm.expectScreen(m, `4\. diff`)
	tm.write("4")
	m = tm.expect(m, "\x1b[?1049h")
	m = tm.expectScreen(m, `(?s)diff of dev/three\s+lines 1–\d+ of \d+.*\+world`)
	tm.write("q")
	m = tm.expect(m, "\x1b[?1049l")

	// Stop asks, then stops dev's session and keeps it listed.
	tm.write("\t")
	m = tm.expectScreen(m, `2\. stop`)
	tm.write("2")
	m = tm.expectScreen(m, `Stop dev/three\? Its agent is ended; the session stays listed\.`)
	time.Sleep(600 * time.Millisecond) // gstack-timing-ok: waits out the inbox's confirm delay, asserts no timing
	tm.write("\r")
	m = tm.expectScreen(m, `stopped session dev/three`)
	m = tm.expectScreen(m, `three\s+dev\s+loop\s+exited`)

	// An ended session's history, saved when it ended.
	tm.write("\t")
	m = tm.expectScreen(m, `3\. history`)
	tm.write("3")
	m = tm.expect(m, "\x1b[?1049h")
	m = tm.expectScreen(m, `(?s)history of dev/three.*ready`)
	tm.write("\x1b")
	m = tm.expect(m, "\x1b[?1049l")
	// Esc clears the filter, then quits.
	tm.write("\x1b")
	tm.expectScreen(m, `esc quit`)
	tm.write("\x1b")
	tm.wait()
	if out := sgrSequence.ReplaceAllString(r.mustRun("agt", "ls"), ""); !regexp.MustCompile(`three\s+exited`).MatchString(out) {
		t.Fatalf("dev after the stop:\n%s", out)
	}
}

// A session that fails fails the command attached to it, with the reason:
// a script running `agt new` sees the agent fail in its exit status.
func TestAttachExitsNonZeroWhenTheSessionFails(t *testing.T) {
	e := newEnv(t, "")
	tm := e.start("new", "demo")
	m := tm.expect(0, "attached to demo")
	tm.write("exit 3\r")
	tm.expect(m, "session demo failed: agent exited with code 3")
	var exit *exec.ExitError
	if err := tm.waitErr(); !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("agt new after the session failed: %v, want exit status 1", err)
	}
}

// Stop session in the overlay ends the attachment as the session's end,
// from `agt attach` and from the inbox, locally and over QUIC: the stream
// the worker closed is not a lost connection to reattach over (which the
// daemon refuses, the session no longer running).
func TestOverlayStopEndsAttachmentEndToEnd(t *testing.T) {
	// An agent that ends on SIGTERM, as a coding agent does (an
	// interactive sh ignores it).
	const loop = "\n[agents.loop]\ncommand = \"/bin/sh\"\nargs = [\"-c\", \"echo ready; while :; do sleep 1; done\"]\n"
	e := newEnv(t, loop)
	stop := func(tm *term, m int) int {
		t.Helper()
		m = tm.expect(m, "ready")
		tm.write("\x19")
		m = tm.expect(m, "Switch session")
		tm.write("x")
		m = tm.expect(m, "Stop session")
		tm.write("\r")
		m = tm.expect(m, "Its agent and terminal end.")
		tm.write("\r")
		return m
	}

	tm := e.start("new", "--agent", "loop", "one")
	m := stop(tm, tm.expect(0, "attached to one"))
	tm.expect(m, "session one finished")
	tm.wait()
	if out := tm.output()[m:]; strings.Contains(out, "not running") || strings.Contains(out, "reconnecting") {
		t.Fatalf("attach after Stop session:\n%q", out)
	}

	tm = e.start("new", "--agent", "loop", "two")
	tm.expect(0, "attached to two")
	tm.write("\x1c")
	tm.wait()
	tm = e.start()
	m = tm.expectScreen(0, `two\s+local\s+loop\s+(running|working|idle)`)
	tm.write("\r")
	m = stop(tm, tm.expect(m, "\x1b[?1049h"))
	m = tm.expect(m, "\x1b[?1049l")
	end := tm.expectScreen(m, `two ended: session two finished`)
	if out := sgrSequence.ReplaceAllString(tm.output()[m:end], ""); strings.Contains(out, "could not attach") {
		t.Fatalf("the inbox after Stop session:\n%q", out)
	}
	tm.write("\x1b")
	tm.wait()

	// Over QUIC a write to the stream the worker ended can fail with a
	// stream error, not a lost connection.
	r := e.remoteEnv("dev", loop)
	tm = e.start("--host", "dev", "new", "-C", r.work, "--agent", "loop", "three")
	m = stop(tm, tm.expect(0, "attached to three"))
	tm.expect(m, "session three finished")
	tm.wait()
	if out := tm.output()[m:]; strings.Contains(out, "not running") || strings.Contains(out, "reconnecting") || strings.Contains(out, "Error") {
		t.Fatalf("remote attach after Stop session:\n%q", out)
	}
}

// Session details says which screen the program is on: from the worker
// under the raw output (with the echo asking for the field too, and
// without it), and from the painter under frames.
func TestOverlayDetailsScreenEndToEnd(t *testing.T) {
	const agents = "\n[agents.full]\ncommand = \"/bin/sh\"\nargs = [\"-c\", \"printf '\\\\033[?1049h'; echo ready; while :; do sleep 1; done\"]\n" +
		"\n[agents.inline]\ncommand = \"/bin/sh\"\nargs = [\"-c\", \"echo ready; while :; do sleep 1; done\"]\n"
	details := func(e *env, name string, tm *term, m int, want string) {
		t.Helper()
		m = tm.expect(m, "ready")
		tm.write("\x19")
		m = tm.expect(m, "Switch session")
		tm.write("details")
		m = tm.expect(m, "Session details")
		tm.write("\r")
		tm.expectScreen(m, `screen\s+`+regexp.QuoteMeta(want))
		d := e.start("detach", name, "--all")
		d.wait()
		tm.wait()
	}
	for _, echo := range []string{"", "\n[composer]\nenabled = false\n"} {
		e := newEnv(t, agents+echo)
		tm := e.start("new", "--agent", "full", "one")
		details(e, "one", tm, tm.expect(0, "attached to one"), "alternate (fullscreen)")
		tm = e.start("new", "--agent", "inline", "two")
		details(e, "two", tm, tm.expect(0, "attached to two"), "primary")
	}

	e := newEnv(t, "")
	r := e.remoteEnv("dev", agents)
	tm := e.start("--host", "dev", "new", "-C", r.work, "--agent", "full", "three")
	details(e, "dev/three", tm, tm.expect(0, "attached to three"), "alternate (fullscreen)")
	tm = e.start("--host", "dev", "new", "-C", r.work, "--agent", "inline", "four")
	details(e, "dev/four", tm, tm.expect(0, "attached to four"), "primary")
}

// `agt --host dev` shows dev alone and never starts this machine's daemon.
func TestInboxLockedToHostEndToEnd(t *testing.T) {
	e := newEnv(t, "")
	r := e.remoteEnv("dev")
	r.startAndDetach("there")
	tm := e.start("--host", "dev")
	m := tm.expectScreen(0, `there\s+dev\s+sh\s+(running|working|idle)`)
	tm.write("\x0e") // ctrl-n
	tm.expectScreen(m, "agt new -C DIR dev/NAME")
	tm.write("\x1b")
	tm.wait()
	if _, err := os.Stat(paths.FromRoot(e.root).Socket); err == nil {
		t.Fatal("agt --host dev started the local daemon")
	}
}

func TestRemoteAttachEndToEnd(t *testing.T) {
	e := newEnv(t, "\n[remote]\nlisten = \"127.0.0.1:0\"\n")
	e.startAndDetach("demo")
	info := e.mustRun("agt", "daemon", "info")
	addr := ""
	for _, line := range strings.Split(info, "\n") {
		if v, ok := strings.CutPrefix(line, "remote: "); ok {
			addr = v
		}
	}
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("remote not listening:\n%s", info)
	}
	daemonKey := strings.TrimSpace(e.mustRun("agtd", "remote", "id"))
	clientKey := strings.TrimSpace(e.mustRun("agt", "remote", "id"))

	// A wrong pin is refused; the right one is added without a prompt.
	if out, err := e.run("agt", "host", "add", "dev", addr, "--fingerprint", clientKey); err == nil || !strings.Contains(out, "not adding `dev`") {
		t.Fatalf("wrong fingerprint: %v\n%s", err, out)
	}
	e.mustRun("agt", "host", "add", "dev", addr, "--fingerprint", daemonKey)
	if out := e.mustRun("agt", "host", "ls", "--no-probe"); !strings.Contains(out, "dev\t"+addr+"\t"+daemonKey) {
		t.Fatalf("host ls --no-probe:\n%s", out)
	}
	if out := e.mustRun("agt", "host", "ls"); !regexp.MustCompile(`dev\s+` + regexp.QuoteMeta(addr) + `\s+unauthorized`).MatchString(out) {
		t.Fatalf("host ls before authorizing:\n%s", out)
	}

	// Until this machine is authorized the daemon refuses it, and the CLI
	// says how to fix that.
	if out, err := e.run("agt", "--host", "dev", "ls"); err == nil || !strings.Contains(out, "agtd remote authorize "+clientKey) {
		t.Fatalf("unauthorized: %v\n%s", err, out)
	}
	e.mustRun("agtd", "remote", "authorize", clientKey, "test")
	if out := e.mustRun("agt", "--host", "dev", "ls"); !strings.Contains(out, "demo") {
		t.Fatalf("remote ls:\n%s", out)
	}
	// Who may connect, and who did, is on record next to the sessions'
	// events. Authorizing a key again changes nothing, so records nothing.
	e.mustRun("agtd", "remote", "authorize", clientKey, "test")
	audit := e.mustRun("agt", "events")
	authorized := regexp.MustCompile(`host\s+notice\s+authorized\s+test \(` + regexp.QuoteMeta(clientKey) + `\) authorized by hand`)
	if n := len(authorized.FindAllString(audit, -1)); n != 1 ||
		!regexp.MustCompile(`host\s+info\s+connected\s+test \(`+regexp.QuoteMeta(clientKey)+`\) connected from 127\.0\.0\.1`).MatchString(audit) {
		t.Fatalf("events after authorizing (%d authorized):\n%s", n, audit)
	}

	// Host health: this machine, the reachable host, and one that is not.
	// `agt host add` refuses a host it cannot reach, so write this one.
	if err := transport.AddHost(paths.FromRoot(e.root).HostsPath(), transport.Host{Name: "gone", Address: "127.0.0.1:9", Fingerprint: daemonKey}); err != nil {
		t.Fatal(err)
	}
	out := e.mustRun("agt", "hosts")
	for _, want := range []string{`local\s+\(this machine\)\s+online\s+\S+\s+1/1`, `dev\s+` + regexp.QuoteMeta(addr) + `\s+online\s+\S+\s+1/1\s+\d+\s+sh\s`, `gone\s+127\.0\.0\.1:9\s+offline`} {
		if !regexp.MustCompile(want).MatchString(out) {
			t.Fatalf("hosts: no %s in\n%s", want, out)
		}
	}
	info = e.mustRun("agt", "host", "info", "dev")
	for _, want := range []string{"fingerprint: " + daemonKey, "status: online", "agents: sh", "capabilities: control-stream"} {
		if !strings.Contains(info, want) {
			t.Fatalf("host info: no %q in\n%s", want, info)
		}
	}
	// Sessions across hosts: here "local" and "dev" are the same daemon,
	// so the same session shows twice, under one global id.
	if out := regexp.MustCompile("\x1b\\[[0-9;]*m").ReplaceAllString(e.mustRun("agt", "ls", "--all"), ""); !regexp.MustCompile(`local\s+demo`).MatchString(out) || !regexp.MustCompile(`dev\s+demo`).MatchString(out) {
		t.Fatalf("ls --all:\n%s", out)
	}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(e.mustRun("agt", "ls", "--all", "--json")), "\n") {
		if !strings.HasPrefix(line, "{") {
			continue // stderr: the unreachable host
		}
		var v struct {
			Address  string `json:"address"`
			GlobalID string `json:"global_id"`
		}
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			t.Fatalf("ls --all --json line %q: %v", line, err)
		}
		if !strings.HasPrefix(v.GlobalID, daemonKey+"/") {
			t.Fatalf("global id %q does not start with the daemon key", v.GlobalID)
		}
		ids = append(ids, v.GlobalID)
	}
	if len(ids) != 2 || ids[0] != ids[1] {
		t.Fatalf("global ids = %v", ids)
	}
	if out := e.mustRun("agt", "status", "dev/demo"); !strings.Contains(out, "host: dev") || !strings.Contains(out, "global_id: "+ids[0]) {
		t.Fatalf("status dev/demo:\n%s", out)
	}
	if out := e.mustRun("agt", "events", "--all"); !strings.Contains(out, "local/demo") || !strings.Contains(out, "dev/demo") {
		t.Fatalf("events --all:\n%s", out)
	}
	e.mustRun("agt", "host", "rm", "gone")

	// Placement picks the lighter host: both are this daemon here, so the
	// tie goes to this machine.
	tm := e.start("--host", "auto", "new", "--cwd", e.work, "placed")
	tm.expect(0, "placing the session on local")
	tm.expect(0, "attached to placed")
	tm.write("\x1c")
	tm.wait()
	// Events come over QUIC too, named by host.
	if out := e.mustRun("agt", "events", "dev/demo"); !strings.Contains(out, "dev/demo  info    created") {
		t.Fatalf("remote events:\n%s", out)
	}
	follow := e.start("--host", "dev", "events", "--follow", "--lines", "0")
	e.mustRun("agt", "--host", "dev", "send-input", "demo",
		`printf '\033]7501;state=blocked:kind=permission:msg=RGVwbG95Pw==\033\\'`+"\r")
	follow.expect(0, "dev/demo  action  blocked")

	// Attach over QUIC with a host/session address.
	tm = e.start("attach", "dev/demo")
	m := tm.expect(0, "attached to demo")
	tm.write("echo over-quic\r")
	tm.expect(m, "over-quic")
	tm.write("\x1c")
	tm.wait()

	e.mustRun("agtd", "remote", "revoke", clientKey)
	if out := e.mustRun("agt", "events"); !regexp.MustCompile(`host\s+notice\s+revoked\s+test \(` + regexp.QuoteMeta(clientKey) + `\) revoked`).MatchString(out) {
		t.Fatalf("events after revoking:\n%s", out)
	}
}

// gitIn runs git in dir for test setup, standing in for an agent at work.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Agent", "GIT_AUTHOR_EMAIL=agent@example.com",
		"GIT_COMMITTER_NAME=Agent", "GIT_COMMITTER_EMAIL=agent@example.com")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// What a session produced, locally and over QUIC: its diff, a diffstat,
// the git section of status, and downloadable artifacts.
func TestDiffAndArtifactsEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	e := newEnv(t, "\n[remote]\nlisten = \"127.0.0.1:0\"\n")
	gitIn(t, e.work, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(e.work, "README"), []byte("hello\n"), 0o644)
	gitIn(t, e.work, "add", ".")
	gitIn(t, e.work, "commit", "-q", "-m", "initial")
	e.startAndDetach("demo")

	// The agent commits something, then leaves an edit and a new file.
	os.WriteFile(filepath.Join(e.work, "feature.go"), []byte("package feature\n"), 0o644)
	gitIn(t, e.work, "add", ".")
	gitIn(t, e.work, "commit", "-q", "-m", "add the feature")
	os.WriteFile(filepath.Join(e.work, "README"), []byte("hello\nworld\n"), 0o644)
	os.WriteFile(filepath.Join(e.work, "notes.txt"), []byte("todo\n"), 0o644)

	diff := e.mustRun("agt", "diff", "demo")
	for _, want := range []string{"+++ b/feature.go", "+world", "+++ b/notes.txt"} {
		if !strings.Contains(diff, want) {
			t.Fatalf("diff lacks %q:\n%s", want, diff)
		}
	}
	if strings.Contains(diff, "\x1b[") {
		t.Fatalf("diff to a pipe is coloured:\n%q", diff)
	}
	if out := e.mustRun("agt", "diff", "--name-only", "demo"); out != "README\nfeature.go\nnotes.txt\n" {
		t.Fatalf("--name-only:\n%s", out)
	}
	if out := e.mustRun("agt", "diff", "--stat", "demo"); !strings.Contains(out, " feature.go | 1 +") || !strings.Contains(out, "3 files changed, 3 insertions(+)") {
		t.Fatalf("--stat:\n%s", out)
	}
	status := e.mustRun("agt", "status", "demo")
	for _, want := range []string{"git_branch: main", "git_commits: 1 since base", "add the feature (Agent,", "git_changed_files: 3 (1 added, 1 modified, 1 untracked), +3 -0"} {
		if !strings.Contains(status, want) {
			t.Fatalf("status lacks %q:\n%s", want, status)
		}
	}
	if out := e.mustRun("agt", "artifacts", "demo"); !strings.Contains(out, "diff\tdiff\t-\t") || !strings.Contains(out, "patch\tpatch\t-\t1 commit since") || !strings.Contains(out, "history.vt\t") {
		t.Fatalf("artifacts:\n%s", out)
	}
	mbox := filepath.Join(e.root, "out.mbox")
	e.mustRun("agt", "artifact", "demo", "patch", "-o", mbox)
	if data, _ := os.ReadFile(mbox); !bytes.Contains(data, []byte("Subject: [PATCH] add the feature")) {
		t.Fatalf("patch artifact:\n%s", data)
	}
	if out, err := e.run("agt", "artifact", "demo", "nope", "-o", filepath.Join(e.root, "nope")); err == nil || !strings.Contains(out, "no artifact `nope`") {
		t.Fatalf("unknown artifact: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(e.root, "nope")); err == nil {
		t.Fatal("a failed download left a file behind")
	}

	// The same over QUIC, with --host and with a host/session address.
	info := e.mustRun("agt", "daemon", "info")
	addr := ""
	for _, line := range strings.Split(info, "\n") {
		if v, ok := strings.CutPrefix(line, "remote: "); ok {
			addr = v
		}
	}
	e.mustRun("agt", "host", "add", "dev", addr, "--fingerprint", strings.TrimSpace(e.mustRun("agtd", "remote", "id")))
	e.mustRun("agtd", "remote", "authorize", strings.TrimSpace(e.mustRun("agt", "remote", "id")), "test")
	if remote := e.mustRun("agt", "--host", "dev", "diff", "demo"); remote != diff {
		t.Fatalf("remote diff differs:\n%s", remote)
	}
	if out := e.mustRun("agt", "diff", "--name-only", "dev/demo"); out != "README\nfeature.go\nnotes.txt\n" {
		t.Fatalf("remote --name-only:\n%s", out)
	}
	if out := e.mustRun("agt", "artifact", "dev/demo", "patch"); !strings.Contains(out, "Subject: [PATCH] add the feature") {
		t.Fatalf("remote patch:\n%s", out)
	}
}

// A remote attachment survives the daemon going away: the CLI shows that it
// is reconnecting, attaches to the same session again when the daemon is
// back, and the detach key still works while it waits.
func TestRemoteAttachReconnects(t *testing.T) {
	// A fixed port, so the restarted daemon listens where the host points.
	probe, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.LocalAddr().String()
	probe.Close()
	e := newEnv(t, "\n[remote]\nlisten = \""+addr+"\"\n")
	e.startAndDetach("demo")
	e.mustRun("agt", "host", "add", "dev", addr, "--fingerprint", strings.TrimSpace(e.mustRun("agtd", "remote", "id")))
	e.mustRun("agtd", "remote", "authorize", strings.TrimSpace(e.mustRun("agt", "remote", "id")), "test")

	tm := e.start("attach", "dev/demo")
	m := tm.expect(0, "attached to demo")
	tm.write("export N=before; echo $N-1\r")
	m = tm.expect(m, "before-1")

	e.mustRun("agt", "daemon", "restart")
	m = tm.expect(m, "connection to dev lost, reconnecting")
	// The session's screen is repainted, and input reaches it again.
	m = tm.expect(m, "before-1")
	tm.write("echo $N-2\r")
	m = tm.expect(m, "before-2")

	// With the daemon gone for good, the CLI keeps retrying until the user
	// detaches.
	s, err := transport.DialUnix(paths.FromRoot(e.root).Socket, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s.SetDeadline(time.Now().Add(5 * time.Second))
	protocol.WriteManagementRequest(s, &protocol.ManagementRequest{Shutdown: &protocol.ManagementShutdown{Force: true}})
	protocol.ReadManagementResponse(s)
	s.Close()
	m = tm.expect(m, "connection to dev lost, reconnecting")
	tm.expect(m, "(attempt 2)")
	tm.write("\x1c")
	tm.wait()
	// Start the daemon again so cleanup can stop the session.
	e.mustRun("agt", "ls")
}

// A remote attachment that loses its connection reattaches only to the
// same incarnation of its session: if the session was removed and another
// started under its name while the client was away, the client says so
// and stops rather than silently attaching to the new one.
func TestRemoteReattachRefusesARecreatedSession(t *testing.T) {
	probe, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.LocalAddr().String()
	probe.Close()
	e := newEnv(t, "\n[remote]\nlisten = \""+addr+"\"\n")
	e.startAndDetach("demo")
	// The client reaches the daemon through a relay that stands in for
	// the network.
	relay := transporttest.NewRelay(t, addr)
	e.mustRun("agt", "host", "add", "dev", relay.Addr(), "--fingerprint", strings.TrimSpace(e.mustRun("agtd", "remote", "id")))
	e.mustRun("agtd", "remote", "authorize", strings.TrimSpace(e.mustRun("agt", "remote", "id")), "test")
	if out := e.mustRun("agt", "status", "demo"); !strings.Contains(out, "uid: ") {
		t.Fatalf("status shows no uid:\n%s", out)
	}

	tm := e.start("attach", "dev/demo")
	m := tm.expect(0, "attached to demo")
	tm.write("echo first-$((1+1))\r")
	m = tm.expect(m, "first-2")

	// The connection is lost, and while the client cannot get back in the
	// session is replaced by another of the same name.
	relay.BlockNew(true)
	e.mustRun("agt", "daemon", "restart")
	m = tm.expect(m, "connection to dev lost, reconnecting")
	e.mustRun("agt", "kill", "--rm", "demo")
	e.startAndDetach("demo")
	relay.BlockNew(false)

	tm.expectWithin(m, "is not the session you were attached to", 30*time.Second)
	if err := tm.waitErr(); err == nil {
		t.Fatal("agt exited cleanly after refusing to reattach")
	}
	if out := e.mustRun("agt", "attachments", "demo"); strings.Contains(out, "attach-") {
		t.Fatalf("the new session got an attachment:\n%s", out)
	}
}

// A blocked status report reaches `agt events --follow --notify` (and
// the user's terminal as a notification), shows in `agt ls` and
// `status`, and attaching acknowledges it; a bell is information only.
// Following survives a daemon restart.
func TestEventsEndToEnd(t *testing.T) {
	e := newEnv(t, "")
	e.startAndDetach("demo")

	follow := e.start("events", "demo", "--follow", "--notify")
	m := follow.expect(0, "created")
	m = follow.expect(m, "started")

	// A bell is recorded as information: no notification, no attention.
	e.mustRun("agt", "send-input", "demo", `printf '\a'`+"\r")
	m = follow.expect(m, "info    bell          bell")

	// The program's own word carries the attention.
	e.mustRun("agt", "send-input", "demo",
		`printf '\033]7501;state=blocked:kind=permission:msg=RGVwbG95Pw==\033\\'`+"\r")
	m = follow.expect(m, "action  blocked       permission: Deploy?")
	m = follow.expect(m, "\a\x1b]9;agtd: demo: permission: Deploy?")

	ls := e.mustRun("agt", "ls")
	if !strings.Contains(ls, "⚠") || !strings.Contains(ls, "blocked") || !strings.Contains(ls, "ATTENTION") {
		t.Fatalf("ls:\n%s", ls)
	}
	status := e.mustRun("agt", "status", "demo")
	for _, want := range []string{"attention: action", "attention_summary: permission: Deploy?", "activity: blocked", "elapsed: "} {
		if !strings.Contains(status, want) {
			t.Fatalf("status lacks %q:\n%s", want, status)
		}
	}
	if out := e.mustRun("agt", "events", "--json", "--level", "action"); !strings.Contains(out, `"kind":"blocked"`) || strings.Contains(out, `"kind":"bell"`) {
		t.Fatalf("events --json:\n%s", out)
	}

	// Looking at the session acknowledges it.
	tm := e.start("attach", "demo")
	tm.expect(0, "attached to demo")
	tm.write("\x1c")
	tm.wait()
	m = follow.expect(m, "acknowledged")
	if ls := e.mustRun("agt", "ls"); strings.Contains(ls, "⚠") {
		t.Fatalf("ls after attach:\n%s", ls)
	}

	// The follower resumes after a restart without repeating anything.
	e.mustRun("agt", "daemon", "restart")
	m = follow.expect(m, "reconnecting")
	m = follow.expect(m, "recovered")
	if n := strings.Count(follow.output(), "action  blocked"); n != 1 {
		t.Fatalf("blocked shown %d times:\n%s", n, follow.output())
	}
}

// A program that reports its own status (OSC 7501) drives the activity,
// events, listings and status end to end: "Deploy?" and "Deployed" ride
// the reports in base64.
func TestProgramStatusEndToEnd(t *testing.T) {
	e := newEnv(t, "")
	e.startAndDetach("demo")

	follow := e.start("events", "demo", "--follow")
	m := follow.expect(0, "started")

	// The shell echoes the command as typed, which is harmless text; the
	// report reaches the terminal when printf runs.
	e.mustRun("agt", "send-input", "demo",
		`printf '\033]7501;state=blocked:kind=permission:app=claude-code:progress=40:msg=RGVwbG95Pw==\033\\'`+"\r")
	m = follow.expect(m, "action  blocked")
	m = follow.expect(m, "permission: Deploy?")

	ls := e.mustRun("agt", "ls")
	if !strings.Contains(ls, "⚠") || !strings.Contains(ls, "blocked") {
		t.Fatalf("ls:\n%s", ls)
	}
	status := e.mustRun("agt", "status", "demo")
	for _, want := range []string{"activity: blocked", "status_app: claude-code", "status_kind: permission",
		"status_progress: 40%", "status_msg: Deploy?", "attention_summary: permission: Deploy?"} {
		if !strings.Contains(status, want) {
			t.Fatalf("status lacks %q:\n%s", want, status)
		}
	}
	if out := e.mustRun("agt", "ls", "--json"); !strings.Contains(out, `"status_kind":"permission"`) ||
		!strings.Contains(out, `"status_progress":40`) {
		t.Fatalf("ls --json:\n%s", out)
	}

	// The program finishes; the record replaces the blocked one.
	e.mustRun("agt", "send-input", "demo", `printf '\033]7501;state=done:msg=RGVwbG95ZWQ=\033\\'`+"\r")
	m = follow.expect(m, "notice  done")
	follow.expect(m, "Deployed")
	if status := e.mustRun("agt", "status", "demo"); !strings.Contains(status, "activity: done") {
		t.Fatalf("status after done:\n%s", status)
	}
}

// A local attachment survives `agt daemon upgrade`, which replaces the
// daemon and hands the session's worker over to the new binary while the
// shell keeps running, and `agt daemon restart`: both times the CLI
// attaches again by itself and the same shell answers.
func TestLocalAttachSurvivesUpgradeAndRestart(t *testing.T) {
	e := newEnv(t, "")
	tm := e.start("new", "demo")
	m := tm.expect(0, "attached to demo")
	tm.write("export N=before; echo $N-1\r")
	m = tm.expect(m, "before-1")

	out := e.mustRun("agt", "daemon", "upgrade")
	if !strings.Contains(out, "Session demo now runs") {
		t.Fatalf("upgrade did not hand the session off:\n%s", out)
	}
	// The daemon restarts first and the worker hands off right after, so
	// the CLI may reattach once or twice (the second time on the worker's
	// SessionRestarting), depending on timing; either way it repaints.
	m = tm.expect(m, "reconnecting")
	m = tm.expect(m, "before-1")
	tm.write("echo $N-2\r")
	m = tm.expect(m, "before-2")

	e.mustRun("agt", "daemon", "restart")
	m = tm.expect(m, "connection to agtd lost, reconnecting")
	m = tm.expect(m, "before-2")
	tm.write("echo $N-3\r")
	m = tm.expect(m, "before-3")
	tm.write("\x1c")
	tm.wait()
}

// `agt host add` without flags shows the daemon's key and asks for the
// code `agtd remote pair` shows there; pairing pins the key and
// authorizes this machine in one step. A wrong code can be retried.
func TestHostAddPairsAtThePrompt(t *testing.T) {
	e := newEnv(t, "\n[remote]\nlisten = \"127.0.0.1:0\"\n")
	e.mustRun("agt", "ls") // starts the daemon
	addr := ""
	for _, line := range strings.Split(e.mustRun("agt", "daemon", "info"), "\n") {
		if v, ok := strings.CutPrefix(line, "remote: "); ok {
			addr = v
		}
	}
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("remote not listening at %q", addr)
	}
	daemonKey := strings.TrimSpace(e.mustRun("agtd", "remote", "id"))

	pair := exec.Command(filepath.Join(binDir, "agtd"), "remote", "pair")
	pair.Env = e.environ()
	var pairOut syncBuffer
	pair.Stdout, pair.Stderr = &pairOut, &pairOut
	if err := pair.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pair.Process.Kill(); pair.Wait() })
	codeRE := regexp.MustCompile(`Pairing code: (\d{3}-\d{3}-\d{3})`)
	var code string
	for deadline := time.Now().Add(10 * time.Second); code == ""; time.Sleep(20 * time.Millisecond) {
		if m := codeRE.FindStringSubmatch(pairOut.String()); m != nil {
			code = m[1]
		} else if time.Now().After(deadline) {
			t.Fatalf("no pairing code:\n%s", pairOut.String())
		}
	}
	wrong := "000-000-000"
	if code == wrong {
		wrong = "000-000-001"
	}

	tm := e.start("host", "add", "dev", addr)
	mark := tm.expect(0, daemonKey)
	mark = tm.expect(mark, "Pairing code: ")
	tm.write(wrong + "\n")
	mark = tm.expect(mark, "wrong pairing code; try again")
	mark = tm.expect(mark, "Pairing code: ")
	tm.write(code + "\n")
	tm.expect(mark, "✓ Paired with `dev`")
	if err := tm.waitErr(); err != nil {
		t.Fatalf("host add: %v\n%s", err, tm.output())
	}
	if err := pair.Wait(); err != nil || !strings.Contains(pairOut.String(), "now authorized") {
		t.Fatalf("agtd remote pair: %v\n%s", err, pairOut.String())
	}
	if out := e.mustRun("agt", "host", "ls", "--no-probe"); !strings.Contains(out, "dev\t"+addr+"\t"+daemonKey) {
		t.Fatalf("host ls --no-probe:\n%s", out)
	}
	e.mustRun("agt", "--host", "dev", "ls")
}

// syncBuffer is a bytes.Buffer that a command writes while a test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Typing is echoed locally in the shell's own prompt: the drawing arrives
// inside synchronized output, keys still reach the shell (batched), and
// Enter runs the command. With the echo off, nothing is drawn.
func TestLocalEchoEndToEnd(t *testing.T) {
	e := newEnv(t, "")
	tm := e.start("new", "demo")
	m := tm.expect(0, "attached to demo")
	m = tm.expect(m, "$ ")
	// The field is asked for once output has been quiet for a moment.
	time.Sleep(500 * time.Millisecond)
	tm.write("echo hi-$((1+2))")
	m = tm.expect(m, "\x1b[?2026h")
	m = tm.expect(m, "echo hi-$((1+2))")
	// The echo holds the shell's own echo until the field confirms the
	// keys, then repaints the screen from a snapshot, in one step, mouse
	// reporting off first so the snapshot alone decides it.
	m = tm.expect(m, "\x1b[?2026h\x1b[?9l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1005l\x1b[?1006l\x1b[?1015l\x1b[?1016l\x1b[2J\x1b[H")
	m = tm.expect(m, "\x1b[?2026l")
	tm.write("\r")
	m = tm.expect(m, "hi-3")
	tm.write("\x1c")
	tm.wait()
	if out := e.mustRun("agt", "history", "demo"); !strings.Contains(out, "hi-3") {
		t.Fatalf("history:\n%s", out)
	}

	e2 := newEnv(t, "\n[composer]\nenabled = false\n")
	tm = e2.start("new", "demo")
	m = tm.expect(0, "$ ")
	time.Sleep(500 * time.Millisecond)
	tm.write("echo off-$((2+2))\r")
	m = tm.expect(m, "off-4")
	if strings.Contains(tm.output(), "\x1b[?2026h") {
		t.Fatal("the echo drew with [composer] enabled = false")
	}
	tm.write("\x1c")
	tm.wait()
}

// The worker answers the agent's colour queries with the colours the
// terminal reported, at once and without the terminal seeing the query;
// the answer survives a live handoff.
func TestTerminalColorsAnswered(t *testing.T) {
	e := newEnv(t, "")
	tm := e.start("new", "demo")
	m := tm.expect(0, "$ ")
	const querier = `stty raw -echo min 0 time 10; printf '\033]11;?\033\\'; r=$(dd bs=1 count=25 2>/dev/null | tr -d '\033'); stty sane; echo "reply:$r"`
	tm.write(querier + "\r")
	m2 := tm.expect(m, "reply:]11;rgb:1e1e/1e1e/2e2e")
	if strings.Contains(tm.output()[m:m2], "\x1b]11;?") {
		t.Fatal("the colour query reached the terminal")
	}
	if out := e.mustRun("agt", "daemon", "upgrade"); !strings.Contains(out, "Session demo now runs") {
		t.Fatalf("upgrade did not hand the session off:\n%s", out)
	}
	m = tm.expect(m2, "$ ")
	tm.write(querier + "\r")
	tm.expect(m, "reply:]11;rgb:1e1e/1e1e/2e2e")
	tm.write("\x1c")
	tm.wait()
}

// relayEnv is an environment whose daemon listens on QUIC, reached through
// a relay as host "dev", with session name started and detached (the
// daemon must be up for the host to be added).
func relayEnv(t *testing.T, name string) (*env, *transporttest.Relay) {
	t.Helper()
	probe, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.LocalAddr().String()
	probe.Close()
	e := newEnv(t, "\n[remote]\nlisten = \""+addr+"\"\n")
	e.startAndDetach(name)
	relay := transporttest.NewRelay(t, addr)
	e.mustRun("agt", "host", "add", "dev", relay.Addr(), "--fingerprint", strings.TrimSpace(e.mustRun("agtd", "remote", "id")))
	e.mustRun("agtd", "remote", "authorize", strings.TrimSpace(e.mustRun("agt", "remote", "id")), "test")
	return e, relay
}

// Over a link with a 150 ms one-way delay the echo draws typed keys at
// once, long before the shell's own echo arrives, and the screen settles on
// what the shell drew.
func TestLocalEchoOverDelayedRelay(t *testing.T) {
	e, relay := relayEnv(t, "demo")
	relay.Delay(150 * time.Millisecond)
	tm := e.start("attach", "dev/demo")
	m := tm.expect(0, "$ ")
	// The field is asked for once output is quiet, a round trip away.
	time.Sleep(time.Second)
	start := time.Now()
	tm.write("echo far-$((2+3))")
	m = tm.expect(m, "\x1b[?2026h")
	m = tm.expect(m, "echo far-$((2+3))")
	if drawn := time.Since(start); drawn > 150*time.Millisecond {
		t.Fatalf("the echo took %v to draw; a round trip is 300 ms", drawn)
	}
	// A remote attachment gets the screen as frames: the shell's echo
	// arrives as the prompt row painted in place, a round trip later,
	// confirming the keys.
	m = tm.expect(m, "\x1b[0m\x1b[K$ echo far-$((2+3))")
	tm.write("\r")
	tm.expect(m, "far-5")
	tm.write("\x1c")
	tm.wait()
}

// The screen arrives as frames when [attach] mode asks for them: rows are
// painted in place, rows that scroll off go into the terminal's own
// scrollback, a resize repaints at the new size, the alternate screen is
// mirrored, and a reattach after a daemon restart repaints from a full
// frame.
func TestFramesEndToEnd(t *testing.T) {
	e := newEnv(t, "\n[attach]\nmode = \"frames\"\n")
	tm := e.start("new", "demo")
	m := tm.expect(0, "attached to demo")
	m = tm.expect(m, "\x1b[1;1H\x1b[0m\x1b[K$ ")
	tm.write("echo frame-$((1+1))\r")
	m = tm.expect(m, "frame-2")
	// More lines than the screen holds (30 rows): the rows leaving are
	// pushed into the scrollback with line feeds at the bottom row.
	tm.write("seq 1 40\r")
	m = tm.expect(m, "\x1b[30;1H\n")
	m = tm.expect(m, "\x1b[0m\x1b[K40")
	// A resize is a full frame at the new size, after a clear.
	if err := pty.Setsize(tm.pty, &pty.Winsize{Rows: 24, Cols: 80}); err != nil {
		t.Fatal(err)
	}
	m = tm.expect(m, "\x1b[2J")
	m = tm.expect(m, "\x1b[24;1H")
	// The alternate screen is entered and left as the program does.
	tm.write("printf '\\033[?1049hTOP'; sleep 0.3; printf '\\033[?1049l'\r")
	m = tm.expect(m, "\x1b[?1049h")
	m = tm.expect(m, "TOP")
	m = tm.expect(m, "\x1b[?1049l")
	// A daemon restart cuts the attachment; the reattach repaints from a
	// full frame and typing goes on. So does a live handoff.
	e.mustRun("agt", "daemon", "restart")
	m = tm.expect(m, "reconnecting")
	m = tm.expect(m, "\x1b[1;1H\x1b[0m\x1b[K")
	tm.write("echo after-$((2+2))\r")
	m = tm.expect(m, "after-4")
	if out := e.mustRun("agt", "daemon", "upgrade"); !strings.Contains(out, "Session demo now runs") {
		t.Fatalf("upgrade did not hand the session off:\n%s", out)
	}
	m = tm.expect(m, "reconnecting")
	m = tm.expect(m, "\x1b[1;1H\x1b[0m\x1b[K")
	tm.write("echo handed-$((3+3))\r")
	m = tm.expect(m, "handed-6")
	tm.write("\x1c")
	tm.wait()
	if out := e.mustRun("agt", "history", "demo"); !strings.Contains(out, "frame-2") || !strings.Contains(out, "after-4") {
		t.Fatalf("history:\n%s", out)
	}
}

// agt bench echo measures a session: markers typed and echoed, confirmed
// by the field, a burst, and a watch.
func TestBenchEcho(t *testing.T) {
	e := newEnv(t, "")
	e.startAndDetach("demo")
	for _, mode := range []string{"raw", "frames"} {
		out := e.mustRun("agt", "bench", "echo", "demo", "--mode", mode, "--count", "3", "--interval", "50ms", "--field", "--burst", "20000", "--watch", "200ms")
		how := "raw output"
		if mode == "frames" {
			how = "frames"
		}
		for _, want := range []string{"session demo on local (attach-", "), " + how, "echo        n=3", "confirmed   n=3", "output/key", "burst       20000 B in", "watch "} {
			if !strings.Contains(out, want) {
				t.Fatalf("%s: no %q in:\n%s", mode, want, out)
			}
		}
	}
}

// Measures how long a remote attachment takes to be usable again after the
// network is gone for 20 s. Run with AGTD_MEASURE=1 and -v; the numbers go
// in BENCHMARKS.md ("Remote interaction").
func TestMeasureResumeAfterBlackHole(t *testing.T) {
	if os.Getenv("AGTD_MEASURE") == "" {
		t.Skip("set AGTD_MEASURE=1 to run this measurement")
	}
	e, relay := relayEnv(t, "demo")
	tm := e.start("attach", "dev/demo")
	m := tm.expect(0, "$ ")
	tm.write("echo before-$((1+1))\r")
	m = tm.expect(m, "before-2")

	relay.Drop(true)
	dropped := time.Now()
	m = tm.expectWithin(m, "reconnecting", 60*time.Second)
	t.Logf("the loss was noticed %v after the network went", time.Since(dropped).Round(100*time.Millisecond))
	time.Sleep(20*time.Second - time.Since(dropped))
	relay.Drop(false)
	back := time.Now()
	// The reattach repaints the screen from a snapshot; keys typed before
	// that are not kept.
	m = tm.expectWithin(m, "before-2", 60*time.Second)
	t.Logf("screen repainted %v after the network came back (20 s black hole)", time.Since(back).Round(100*time.Millisecond))
	tm.write("echo after-$((2+2))\r")
	m = tm.expectWithin(m, "after-4", 30*time.Second)
	t.Logf("input answered %v after the network came back", time.Since(back).Round(100*time.Millisecond))
	tm.write("\x1c")
	tm.wait()
}

// Agents start through the user's login shell, so they get what an
// interactive shell's rc files export: on Debian, ~/.bashrc below its
// interactive guard, which a daemon started through `bash -l -c` never
// reads. An agent with login_shell = false starts directly.
func TestLoginShellEndToEnd(t *testing.T) {
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("no /bin/bash")
	}
	e := newEnv(t, "\n[agents.direct]\ncommand = \"/bin/sh\"\nlogin_shell = false\n")
	home := filepath.Join(e.root, "home")
	os.Mkdir(home, 0o700)
	os.WriteFile(filepath.Join(home, ".profile"), []byte(`. "$HOME/.bashrc"`+"\n"), 0o600)
	os.WriteFile(filepath.Join(home, ".bashrc"), []byte("case $- in *i*) ;; *) return;; esac\nexport LLMD_PROBE=from-rc\n"), 0o600)
	e.extraEnv = []string{"SHELL=/bin/bash", "HOME=" + home, "BASH_ENV=", "ENV=", "TERM_PROGRAM=", "LLMD_PROBE="}

	probe := func(name, want string) {
		t.Helper()
		e.mustRun("agt", "send-input", name, `echo "probe:[$LLMD_PROBE]"`+"\r")
		deadline := time.Now().Add(5 * time.Second)
		for out := ""; !strings.Contains(out, want); out = e.mustRun("agt", "history", name) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: no %q in history:\n%s", name, want, out)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	e.startAndDetach("demo")
	probe("demo", "probe:[from-rc]")
	tm := e.start("new", "--agent", "direct", "plain")
	tm.expect(0, "attached to plain")
	tm.write("\x1c")
	tm.wait()
	probe("plain", "probe:[]")
}

// `agt new --detach --prompt-file` starts a session without attaching,
// prints its address, and the agent gets the prompt by itself: from a file
// here, and from standard input on a remote host, whose daemon holds the
// prompt with no client left.
func TestNewDetachedWithPromptEndToEnd(t *testing.T) {
	reader := "\n[agents.reader]\ncommand = \"/bin/sh\"\nargs = [\"-c\", 'stty -echo; echo ready; while IFS= read -r l; do echo \"got:$l\"; done']\n"
	e := newEnv(t, reader)
	file := filepath.Join(e.root, "TASK.md")
	if err := os.WriteFile(file, []byte("fix the flaky test\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := e.mustRun("agt", "new", "--detach", "--agent", "reader", "--prompt-file", file, "task"); out != "task\n" {
		t.Fatalf("agt new --detach printed %q", out)
	}
	eventually(t, "the prompt in the session", func() bool {
		out, _ := e.run("agt", "history", "task")
		return strings.Contains(out, "got:fix the flaky test")
	})

	if out, err := e.run("agt", "new", "-d", "--prompt", "x", "--prompt-file", file, "both"); err == nil || !strings.Contains(out, "not both") {
		t.Fatalf("--prompt with --prompt-file: %v\n%s", err, out)
	}

	r := e.remoteEnv("dev", reader)
	cmd := exec.Command(filepath.Join(binDir, "agt"), "--host", "dev", "new", "-d", "-C", r.work, "--agent", "reader", "--prompt-file", "-", "far")
	cmd.Env, cmd.Dir = e.environ(), e.work
	cmd.Stdin = strings.NewReader("over quic")
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "dev/far\n" {
		t.Fatalf("remote agt new --detach: %v\n%s", err, out)
	}
	eventually(t, "the prompt in the remote session", func() bool {
		out, _ := e.run("agt", "history", "dev/far")
		return strings.Contains(out, "got:over quic")
	})
}

// eventually waits up to 10s for cond.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// exitStatus is the exit status a finished command reported.
func exitStatus(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("command did not run: %v", err)
	}
	return exit.ExitCode()
}

// `agt wait` blocks until the session reaches the awaited state, and its
// exit status tells an awaited state (0) from blocked (3), a session that
// ended (5), a timeout (124) and a wait that could not start (1, 2).
func TestWaitEndToEnd(t *testing.T) {
	e := newEnv(t, "")
	e.startAndDetach("demo")

	type result struct {
		out string
		err error
	}
	background := func(args ...string) <-chan result {
		done := make(chan result, 1)
		go func() {
			out, err := e.run("agt", args...)
			done <- result{out, err}
		}()
		return done
	}
	finish := func(done <-chan result) result {
		t.Helper()
		select {
		case r := <-done:
			return r
		case <-time.After(20 * time.Second):
			t.Fatal("agt wait did not return")
			return result{}
		}
	}

	// A shell reports nothing, so it is working, and stays so.
	out, err := e.run("agt", "wait", "demo", "--timeout", "500ms")
	if code := exitStatus(t, err); code != 124 || !strings.Contains(out, "working") || !strings.Contains(out, "timed out after 500ms") {
		t.Fatalf("timeout: status %d\n%s", code, out)
	}

	// The program's report ends the wait.
	waiting := background("wait", "demo", "--until", "done", "--json", "--timeout", "15s")
	time.Sleep(300 * time.Millisecond)
	e.mustRun("agt", "send-input", "demo", `printf '\033]7501;state=done:msg=RGVwbG95ZWQ=\033\\'`+"\r")
	r := finish(waiting)
	if code := exitStatus(t, r.err); code != 0 || !strings.Contains(r.out, `"state":"done"`) ||
		!strings.Contains(r.out, `"reached":true`) || !strings.Contains(r.out, "Deployed") {
		t.Fatalf("done: status %d\n%s", code, r.out)
	}

	// Blocked ends a wait for done with a status of its own, and is a
	// state that can be awaited.
	e.mustRun("agt", "send-input", "demo",
		`printf '\033]7501;state=blocked:kind=permission:msg=RGVwbG95Pw==\033\\'`+"\r")
	out, err = e.run("agt", "wait", "demo", "--timeout", "15s")
	if code := exitStatus(t, err); code != 3 || !strings.Contains(out, "blocked  permission: Deploy?") || !strings.Contains(out, "demo is blocked, not done") {
		t.Fatalf("blocked: status %d\n%s", code, out)
	}
	if out, err := e.run("agt", "wait", "demo", "--until", "done,blocked"); err != nil {
		t.Fatalf("--until done,blocked: %v\n%s", err, out)
	}

	// The session ending ends every wait.
	// Waiting for working would end at once (3) while the session is
	// still blocked, so let the shell run the report first.
	e.mustRun("agt", "send-input", "demo", `printf '\033]7501;state=working\033\\'`+"\r")
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(e.mustRun("agt", "status", "demo"), "activity: working"); {
		if time.Now().After(deadline) {
			t.Fatal("the session did not start working")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if out, err := e.run("agt", "wait", "demo", "--until", "working", "--timeout", "15s"); err != nil {
		t.Fatalf("--until working: %v\n%s", err, out)
	}
	waiting = background("wait", "demo", "--timeout", "15s")
	time.Sleep(300 * time.Millisecond)
	e.mustRun("agt", "kill", "demo")
	r = finish(waiting)
	if code := exitStatus(t, r.err); code != 5 || !strings.Contains(r.out, "exited") {
		t.Fatalf("killed: status %d\n%s", code, r.out)
	}
	if out, err := e.run("agt", "wait", "demo", "--until", "exited"); err != nil || !strings.HasPrefix(out, "exited") {
		t.Fatalf("--until exited: %v\n%s", err, out)
	}

	// A wait that cannot start.
	out, err = e.run("agt", "wait", "nope")
	if code := exitStatus(t, err); code != 1 || !strings.Contains(out, "not found") {
		t.Fatalf("unknown session: status %d\n%s", code, out)
	}
	_, err = e.run("agt", "wait", "demo", "--until", "finished")
	if code := exitStatus(t, err); code != 2 {
		t.Fatalf("bad --until: status %d", code)
	}
}

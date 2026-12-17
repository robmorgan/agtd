package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"agtd.sh/internal/protocol"
	"agtd.sh/internal/transport"
)

// parse finds the command args name and parses its flags, as Execute
// would, without running it.
func parse(t *testing.T, args ...string) (*cobra.Command, []string) {
	t.Helper()
	root := (&app{}).rootCommand()
	cmd, rest, err := root.Find(args)
	if err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	if err := cmd.ParseFlags(rest); err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	if err := cmd.ValidateArgs(cmd.Flags().Args()); err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	return cmd, cmd.Flags().Args()
}

func TestCommandsParse(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		path  string
		pos   []string
		flags map[string]string
	}{
		{[]string{"new", "fix-failing-tests"}, "agt new", []string{"fix-failing-tests"}, nil},
		{[]string{"new", "--cwd", "/tmp", "--agent", "codex", "--workspace", "mono", "x"}, "agt new", []string{"x"}, map[string]string{"cwd": "/tmp", "agent": "codex", "workspace": "mono"}},
		{[]string{"new", "-w", "mono", "-C", "svc", "dev/x"}, "agt new", []string{"dev/x"}, map[string]string{"cwd": "svc", "workspace": "mono"}},
		{[]string{"new", "--detach", "--prompt-file", "TASK.md", "x"}, "agt new", []string{"x"}, map[string]string{"detach": "true", "prompt-file": "TASK.md"}},
		{[]string{"new", "-d", "-p", "fix it"}, "agt new", nil, map[string]string{"detach": "true", "prompt": "fix it"}},
		{[]string{"rm", "demo"}, "agt rm", []string{"demo"}, nil},
		{[]string{"kill", "--rm", "demo"}, "agt kill", []string{"demo"}, map[string]string{"rm": "true"}},
		{[]string{"detach"}, "agt detach", nil, nil},
		{[]string{"detach", "demo", "--attach", "a1"}, "agt detach", []string{"demo"}, map[string]string{"attach": "a1"}},
		{[]string{"attachments", "demo"}, "agt attachments", []string{"demo"}, nil},
		{[]string{"history", "demo", "--vt"}, "agt history", []string{"demo"}, map[string]string{"vt": "true"}},
		{[]string{"ls"}, "agt list", nil, nil},
		{[]string{"sessions"}, "agt list", nil, nil},
		{[]string{"workspace", "add", "mono", "~/src"}, "agt workspace add", []string{"mono", "~/src"}, nil},
		{[]string{"workspace", "ls"}, "agt workspace list", nil, nil},
		{[]string{"daemon", "restart"}, "agt server restart", nil, nil},
		{[]string{"daemon", "stats"}, "agt server stats", nil, nil},
		{[]string{"status", "--stats", "demo"}, "agt status", []string{"demo"}, map[string]string{"stats": "true"}},
		{[]string{"status", "--json", "--stats", "demo"}, "agt status", []string{"demo"}, map[string]string{"json": "true", "stats": "true"}},
		{[]string{"daemon", "upgrade"}, "agt server upgrade", nil, nil},
		{[]string{"server", "info"}, "agt server info", nil, nil},
		{[]string{"server", "install", "ssh://me@devbox:2222", "--name", "dev", "--listen", "100.64.0.5", "--yes"}, "agt server install", []string{"ssh://me@devbox:2222"}, map[string]string{"name": "dev", "listen": "100.64.0.5", "yes": "true"}},
		{[]string{"host", "add", "dev", "10.0.0.1:7433", "--fingerprint", "SHA256:x"}, "agt host add", []string{"dev", "10.0.0.1:7433"}, map[string]string{"fingerprint": "SHA256:x"}},
		{[]string{"--host", "dev", "ls"}, "agt list", nil, map[string]string{"host": "dev"}},
		{[]string{"-H", "dev", "ls"}, "agt list", nil, map[string]string{"host": "dev"}},
		{[]string{"runtime", "demo"}, "agt runtime", []string{"demo"}, nil},
		{[]string{"diff", "demo"}, "agt diff", []string{"demo"}, nil},
		{[]string{"diff", "--stat", "dev/demo"}, "agt diff", []string{"dev/demo"}, map[string]string{"stat": "true"}},
		{[]string{"--host", "dev", "diff", "--name-only", "demo"}, "agt diff", []string{"demo"}, map[string]string{"name-only": "true", "host": "dev"}},
		{[]string{"artifacts", "demo"}, "agt artifacts", []string{"demo"}, nil},
		{[]string{"artifact", "demo", "patch", "-o", "out.mbox"}, "agt artifact", []string{"demo", "patch"}, map[string]string{"output": "out.mbox"}},
		{[]string{"events"}, "agt events", nil, map[string]string{"follow": "false", "lines": "20"}},
		{[]string{"events", "dev/demo", "-f", "--json", "--notify", "--level", "action", "--exec", "echo hi", "-n", "5", "--after", "42"},
			"agt events", []string{"dev/demo"}, map[string]string{"follow": "true", "json": "true", "notify": "true", "level": "action", "exec": "echo hi", "lines": "5"}},
		{[]string{"wait", "demo"}, "agt wait", []string{"demo"}, map[string]string{"until": "done", "timeout": "0s"}},
		{[]string{"wait", "dev/demo", "--until", "done,idle", "--timeout", "30m", "--json"}, "agt wait", []string{"dev/demo"},
			map[string]string{"until": "done,idle", "timeout": "30m0s", "json": "true"}},
	} {
		cmd, pos := parse(t, tc.args...)
		if cmd.CommandPath() != tc.path || strings.Join(pos, " ") != strings.Join(tc.pos, " ") {
			t.Errorf("%v: %s %v", tc.args, cmd.CommandPath(), pos)
		}
		for name, want := range tc.flags {
			if got := cmd.Flags().Lookup(name).Value.String(); got != want {
				t.Errorf("%v: --%s = %q, want %q", tc.args, name, got, want)
			}
		}
	}
}

func TestSendInputArguments(t *testing.T) {
	for _, tc := range []struct {
		args          []string
		session, data string
		source, host  string
	}{
		{[]string{"demo", "hello", "world"}, "demo", "hello world", "", ""},
		{[]string{"demo", "-n", "--flag", "x"}, "demo", "-n --flag x", "", ""},
		{[]string{"--source-session-id", "other", "demo", "hi"}, "demo", "hi", "other", ""},
		{[]string{"--source-session-id=other", "demo", "--", "-x"}, "demo", "-x", "other", ""},
		{[]string{"--host", "dev", "demo", "hi"}, "demo", "hi", "", "dev"},
		{[]string{"-H", "dev", "demo", "-H", "x"}, "demo", "-H x", "", "dev"},
		{[]string{"-H=dev", "demo", "hi"}, "demo", "hi", "", "dev"},
		{[]string{"--compose", "demo", "run", "it"}, "demo", "run it", "", ""},
		{[]string{"demo", "--compose", "x"}, "demo", "--compose x", "", ""},
	} {
		in, err := parseSendInput(tc.args)
		if err != nil || in.session != tc.session || strings.Join(in.data, " ") != tc.data || in.source != tc.source || in.host != tc.host {
			t.Errorf("%v: %+v %v", tc.args, in, err)
		}
		if in.compose != (tc.args[0] == "--compose") {
			t.Errorf("%v: compose %v", tc.args, in.compose)
		}
	}
	var usage usageError
	if _, err := parseSendInput([]string{"demo"}); !errors.As(err, &usage) {
		t.Errorf("missing data: %v", err)
	}
	if _, err := parseSendInput([]string{"-h"}); !errors.Is(err, errHelp) {
		t.Errorf("-h: %v", err)
	}
}

func TestHelp(t *testing.T) {
	var root bytes.Buffer
	writeHelp(&root, (&app{}).rootCommand())
	help := root.String()
	for _, want := range []string{"agtd - agent multiplexer", "agt " + Version, "list         List known sessions [aliases: ls]", "-V, --version"} {
		if !strings.Contains(help, want) {
			t.Errorf("root help lacks %q:\n%s", want, help)
		}
	}
	if strings.Contains(help, "\n  runtime") || strings.Contains(help, "\n  sessions") {
		t.Errorf("root help shows hidden commands:\n%s", help)
	}
	if !strings.Contains(help, "\n  server ") || strings.Contains(help, "\n  daemon ") {
		t.Errorf("root help should list server, not its old name daemon:\n%s", help)
	}
	server, _ := parse(t, "daemon")
	var b bytes.Buffer
	writeHelp(&b, server)
	if strings.Contains(b.String(), "agtd - agent multiplexer") || !strings.Contains(b.String(), "agt server") || !strings.Contains(b.String(), "install") {
		t.Errorf("server help:\n%s", b.String())
	}
}

func TestMainExitStatus(t *testing.T) {
	t.Setenv("AGTD_DIR", filepath.Join(t.TempDir(), "root"))
	if got := Main([]string{"no-such-command"}); got != 2 {
		t.Errorf("unknown command: %d", got)
	}
	if got := Main([]string{"attach"}); got != 2 {
		t.Errorf("missing argument: %d", got)
	}
	if got := Main([]string{"--version"}); got != 0 {
		t.Errorf("--version: %d", got)
	}
}

func TestSessionAddressesSelectAHost(t *testing.T) {
	a, b := "devbox/auth", "devbox/other"
	if host, err := takeSessionHost([]*string{&a, &b}); err != nil || host != "devbox" || a != "auth" || b != "other" {
		t.Fatalf("%q %v %q %q", host, err, a, b)
	}
	plain := "auth"
	if host, err := takeSessionHost([]*string{&plain, nil}); err != nil || host != "" || plain != "auth" {
		t.Fatalf("plain: %q %v", host, err)
	}
	for _, bad := range []string{"/auth", "devbox/"} {
		id := bad
		if _, err := takeSessionHost([]*string{&id}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	x, y := "one/a", "two/b"
	if _, err := takeSessionHost([]*string{&x, &y}); err == nil || !strings.Contains(err.Error(), "different hosts") {
		t.Fatalf("conflict: %v", err)
	}
}

// `agt new HOST/NAME` starts NAME on HOST: the address picks the host
// before the request is built, so the name is sent without its prefix and
// the cwd is checked as a path on that host.
func TestNewSessionAddressSelectsHost(t *testing.T) {
	a := &app{paths: testClient(t).paths}
	if err := os.MkdirAll(filepath.Dir(a.paths.HostsPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	const fp = "SHA256:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU"
	if err := transport.AddHost(a.paths.HostsPath(), transport.Host{Name: "dev", Address: "10.0.0.1:7433", Fingerprint: fp}); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stop before dialing")
	build := func(addr, cwd, workspace string) (*client, *protocol.CreateSession, error) {
		name := addr
		var req *protocol.CreateSession
		c, err := a.connect([]*string{&name}, "", func(c *client) (err error) {
			if req, err = c.newSessionRequest(name, cwd, "", workspace); err != nil {
				return err
			}
			return stop
		})
		if c == nil {
			c = a.client
		}
		return c, req, err
	}
	c, req, err := build("dev/x", "", "mono")
	if !errors.Is(err, stop) || c.host == nil || c.host.Name != "dev" || req.Name == nil || *req.Name != "x" || *req.Workspace != "mono" {
		t.Fatalf("dev/x: %v %+v %+v", err, c.host, req)
	}
	if _, _, err := build("dev/x", "", ""); err == nil || !strings.Contains(err.Error(), "needs -w/--workspace") {
		t.Fatalf("no directory: %v", err)
	}
	if _, _, err := build("nosuch/x", "", "mono"); err == nil || !strings.Contains(err.Error(), "unknown host `nosuch`") {
		t.Fatalf("unknown host: %v", err)
	}
}

func TestResolveCwd(t *testing.T) {
	dir := t.TempDir()
	canonical, _ := filepath.EvalSymlinks(dir)
	if got, err := resolveCwd(dir); err != nil || got != canonical {
		t.Fatalf("%q %v", got, err)
	}
	t.Chdir(dir)
	if got, err := resolveCwd(""); err != nil || got != canonical {
		t.Fatalf("current directory: %q %v", got, err)
	}
	missing := filepath.Join(dir, "missing")
	if _, err := resolveCwd(missing); err == nil || err.Error() != "working directory `"+missing+"` does not exist" {
		t.Fatalf("missing: %v", err)
	}
	file := filepath.Join(dir, "file")
	os.WriteFile(file, nil, 0o600)
	if _, err := resolveCwd(file); err == nil || !strings.Contains(err.Error(), "is not a directory") {
		t.Fatalf("file: %v", err)
	}
}

func TestNewSessionRequest(t *testing.T) {
	c := testClient(t)
	dir := t.TempDir()
	t.Chdir(dir)
	canonical, _ := filepath.EvalSymlinks(dir)
	req, err := c.newSessionRequest("", "", "", "")
	if err != nil || req.Cwd != canonical || req.Agent != "claude" || req.Name != nil || req.Workspace != nil {
		t.Fatalf("defaults: %+v %v", req, err)
	}
	os.MkdirAll(c.paths.Root, 0o700)
	os.WriteFile(c.paths.Config, []byte("default_agent = \"codex\"\n[agents.codex]\ncommand = \"codex\"\n"), 0o600)
	if req, _ := c.newSessionRequest("", "", "", ""); req.Agent != "codex" {
		t.Fatalf("configured default: %q", req.Agent)
	}
	req, err = c.newSessionRequest(" fix ", dir, "zed", "")
	if err != nil || *req.Name != "fix" || req.Agent != "zed" {
		t.Fatalf("explicit: %+v %v", req, err)
	}
	if _, err := c.newSessionRequest("Bad", "", "", ""); err == nil || !strings.Contains(err.Error(), "invalid session name `Bad`") {
		t.Fatalf("bad name: %v", err)
	}
	// With a workspace the cwd is relative and sent as given.
	req, err = c.newSessionRequest("", "sub/dir", "", " mono ")
	if err != nil || req.Cwd != "sub/dir" || *req.Workspace != "mono" {
		t.Fatalf("workspace: %+v %v", req, err)
	}
	if _, err := c.newSessionRequest("", "/abs", "", "mono"); err == nil {
		t.Fatal("absolute cwd in a workspace accepted")
	}
}

func TestRemotePaths(t *testing.T) {
	for cwd, ok := range map[string]bool{"/srv/x": true, "~": true, "~/x": true, "x": false, "~other": false, "": false} {
		if _, err := remoteCwd("devbox", cwd); (err == nil) != ok {
			t.Errorf("remoteCwd %q: %v", cwd, err)
		}
		if cwd == "" {
			continue
		}
		if _, err := remoteWorkspacePath("devbox", cwd); (err == nil) != ok {
			t.Errorf("remoteWorkspacePath %q: %v", cwd, err)
		}
	}
	if got, err := workspacePath("~/src"); err != nil || got != "~/src" {
		t.Fatalf("~ path: %q %v", got, err)
	}
	dir := t.TempDir()
	canonical, _ := filepath.EvalSymlinks(dir)
	if got, err := workspacePath(dir); err != nil || got != canonical {
		t.Fatalf("resolved: %q %v", got, err)
	}
}

func TestDetachSessionID(t *testing.T) {
	t.Setenv("AGTD_SESSION_ID", "")
	if _, err := resolveDetachSessionID(""); err == nil {
		t.Fatal("no session outside a managed session")
	}
	t.Setenv("AGTD_SESSION_ID", "inside")
	if got, _ := resolveDetachSessionID(""); got != "inside" {
		t.Fatalf("from env: %q", got)
	}
	if got, _ := resolveDetachSessionID("explicit"); got != "explicit" {
		t.Fatalf("explicit: %q", got)
	}
}

func TestDaemonExecutable(t *testing.T) {
	if got, _ := daemonExecutableFrom("/custom/agtd", "/bin/agt", nil); got != "/custom/agtd" {
		t.Fatalf("AGTD_BIN: %q", got)
	}
	if got, _ := daemonExecutableFrom("", "/opt/bin/agt", nil); got != "/opt/bin/agtd" {
		t.Fatalf("next to agent: %q", got)
	}
}

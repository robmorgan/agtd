package cli

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"agtd.sh/internal/transport"
)

// installScriptURL is install.sh as published; `agt server install` runs it
// on the remote machine.
const installScriptURL = "https://agtd.sh/install.sh"

// serverInstallOptions are `agt server install`'s flags.
type serverInstallOptions struct {
	name    string // the host's name here (default: from the address)
	listen  string // [remote] listen on the server (default: detected there)
	address string // what this machine dials (default: what the server listens on)
	version string // the release to install (default: the latest)
	yes     bool   // listen on a non-Tailscale address without asking
	noPair  bool   // install only
}

// sshTarget is where `agt server install` logs in.
type sshTarget struct {
	user, host, port string
}

// parseSSHTarget parses ssh://[USER@]HOST[:PORT], or the same without the
// scheme.
func parseSSHTarget(s string) (sshTarget, error) {
	bad := fmt.Errorf("`%s` is not an SSH address (expected ssh://[USER@]HOST[:PORT])", s)
	raw := s
	if !strings.Contains(raw, "://") {
		raw = "ssh://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "ssh" || u.Hostname() == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return sshTarget{}, bad
	}
	t := sshTarget{host: u.Hostname(), port: u.Port()}
	if u.User != nil {
		if _, hasPassword := u.User.Password(); hasPassword {
			return sshTarget{}, fmt.Errorf("`%s` has a password; ssh asks for one itself when it needs it", s)
		}
		t.user = u.User.Username()
	}
	if strings.HasPrefix(t.host, "-") || strings.HasPrefix(t.user, "-") {
		return sshTarget{}, bad
	}
	return t, nil
}

// destination is the target as ssh takes it, the port aside.
func (t sshTarget) destination() string {
	if t.user != "" {
		return t.user + "@" + t.host
	}
	return t.host
}

func (t sshTarget) String() string {
	s := "ssh://" + t.destination()
	if t.port != "" {
		s += ":" + t.port
	}
	return s
}

// hostNameFrom makes a host name for agt out of a machine's name: its first
// DNS label, lowercased, with anything a name cannot hold turned into
// hyphens. It returns "" when nothing usable is left.
func hostNameFrom(machine string) string {
	if net.ParseIP(machine) != nil {
		return ""
	}
	label, _, _ := strings.Cut(strings.ToLower(machine), ".")
	var b strings.Builder
	for _, c := range label {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteRune(c)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if len(name) > 64 {
		name = strings.Trim(name[:64], "-")
	}
	if transport.ValidHostName(name) != nil {
		return ""
	}
	return name
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:=@%+,") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// remoteAgtd is the command line that runs the installed agtd with args on
// the server from the user's login shell, the way install.sh starts it, so
// that a daemon it starts or restarts hands sessions the login PATH. It is
// wrapped in sh -c because the account's own shell, which ssh runs it with,
// may not be a POSIX one.
func remoteAgtd(args ...string) string {
	inner := `exec "${SHELL:-/bin/sh}" -l -c 'exec "$0" "$@"' "$HOME/.local/bin/agtd"`
	for _, a := range args {
		inner += " " + shellQuote(a)
	}
	return "sh -c " + shellQuote(inner)
}

// remoteInstall is the command line that runs install.sh on the server.
func remoteInstall(version string) string {
	inner := "curl -fsSL " + shellQuote(installScriptURL) + " | "
	if version != "" {
		inner += "AGTD_VERSION=" + shellQuote(version) + " "
	}
	inner += "bash"
	return "sh -c " + shellQuote(inner)
}

// pairingPrompt is what `agtd remote pair` prints: its code, and the
// address it tells clients to dial (empty when the line is missing).
type pairingPrompt struct {
	code, address string
}

// readPairingPrompt reads `agtd remote pair`'s output until it has shown
// its code, keeping what it read in seen for an error message.
func readPairingPrompt(r *bufio.Reader, seen *bytes.Buffer) (pairingPrompt, error) {
	var p pairingPrompt
	for {
		line, err := r.ReadString('\n')
		seen.WriteString(line)
		line = strings.TrimSpace(line)
		if code, ok := strings.CutPrefix(line, "Pairing code: "); ok {
			p.code = strings.TrimSpace(code)
		}
		// "  agt host add NAME ADDRESS --code CODE" follows the code.
		if f := strings.Fields(line); len(f) >= 5 && f[0] == "agt" && f[1] == "host" && f[2] == "add" {
			p.address = f[4]
			return p, nil
		}
		// The waiting line ends the instructions, whatever they were.
		if p.code != "" && strings.HasPrefix(line, "Waiting until") {
			return p, nil
		}
		if err != nil {
			if p.code != "" {
				return p, nil
			}
			return p, errors.New("`agtd remote pair` did not show a pairing code")
		}
	}
}

// dialAddress is the address this machine dials: the one the server told
// clients to use, unless it listens on every interface (or did not say),
// when it is the host this machine logged in to, on the listener's port.
func dialAddress(advertised string, t sshTarget) string {
	port := transport.DefaultPort
	if host, p, err := net.SplitHostPort(advertised); err == nil {
		port = p
		if ip := net.ParseIP(host); host != "ADDRESS" && host != "" && (ip == nil || !ip.IsUnspecified()) {
			return advertised
		}
	}
	return net.JoinHostPort(t.host, port)
}

// sshSession runs commands on one server over a shared ssh connection, so
// the user authenticates once.
type sshSession struct {
	target sshTarget
	dir    string // holds the control socket
}

func newSSHSession(t sshTarget) (*sshSession, error) {
	if _, err := exec.LookPath("ssh"); err != nil {
		return nil, errors.New("`agt server install` needs ssh on PATH")
	}
	// A control socket's path must fit in a sockaddr_un (104 bytes on
	// macOS), so it is a short name in a fresh directory.
	dir, err := os.MkdirTemp("", "agt-ssh")
	if err != nil {
		return nil, err
	}
	return &sshSession{target: t, dir: dir}, nil
}

// command is ssh running remote on the server. tty asks for a terminal
// there: -t when this one has one (for sudo's and agtd's questions), -tt
// to force one (so the remote command is hung up on when ssh goes away).
func (s *sshSession) command(tty string, remote string) *exec.Cmd {
	args := []string{
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + s.dir + "/c",
		"-o", "ControlPersist=120",
	}
	if s.target.port != "" {
		args = append(args, "-p", s.target.port)
	}
	if tty != "" {
		args = append(args, tty)
	}
	args = append(args, "--", s.target.destination(), remote)
	return exec.Command("ssh", args...)
}

// run runs remote with this terminal's stdio.
func (s *sshSession) run(remote string) error {
	tty := ""
	if isTerminal(os.Stdin) && isTerminal(os.Stdout) {
		tty = "-t"
	}
	cmd := s.command(tty, remote)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// output runs remote and returns its standard output.
func (s *sshSession) output(remote string) (string, error) {
	cmd := s.command("", remote)
	cmd.Stdin = nil
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
	}
	return string(out), err
}

func (s *sshSession) close() {
	exit := exec.Command("ssh", "-o", "ControlPath="+s.dir+"/c", "-O", "exit", "--", s.target.destination())
	exit.Stdout, exit.Stderr = io.Discard, io.Discard
	exit.Run()
	os.RemoveAll(s.dir)
}

func step(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "==> "+format+"\n", args...)
}

// serverInstall is `agt server install`: install agtd on a machine over
// SSH, turn on its remote access, and pair this machine with it, so `agt
// --host NAME` works when it finishes. Running it again upgrades the
// server (install.sh hands running sessions over live) and leaves remote
// access and an existing pairing as they are.
func (a *app) serverInstall(addr string, opts serverInstallOptions) error {
	target, err := parseSSHTarget(addr)
	if err != nil {
		return usageError{err}
	}
	if opts.name != "" {
		if err := transport.ValidHostName(opts.name); err != nil {
			return err
		}
	}
	if opts.address != "" {
		if opts.address, err = transport.WithDefaultPort(opts.address); err != nil {
			return err
		}
	}
	ssh, err := newSSHSession(target)
	if err != nil {
		return err
	}
	defer ssh.close()

	step("Connecting to %s", target)
	machine, err := ssh.output(`sh -c 'uname -sm; hostname'`)
	if err != nil {
		return fmt.Errorf("could not log in to %s: %w", target, err)
	}
	platform, hostname, _ := strings.Cut(strings.TrimSpace(machine), "\n")
	fmt.Fprintf(os.Stderr, "    %s (%s)\n", strings.TrimSpace(hostname), platform)

	name := opts.name
	if name == "" {
		if name = hostNameFrom(target.host); name == "" {
			name = hostNameFrom(strings.TrimSpace(hostname))
		}
		if name == "" {
			return fmt.Errorf("could not make a host name from %s; pass --name NAME", target.host)
		}
	}
	existing, lookupErr := transport.LookupHost(a.paths.HostsPath(), name)
	paired := lookupErr == nil

	if opts.version != "" {
		step("Installing the agt server (agtd %s)", opts.version)
	} else {
		step("Installing the agt server (agtd)")
	}
	if err := ssh.run(remoteInstall(opts.version)); err != nil {
		return fmt.Errorf("install.sh failed on %s: %w", target, err)
	}

	status, err := ssh.output(remoteAgtd("remote", "status"))
	if err != nil {
		return fmt.Errorf("could not ask the agt server about remote access: %w", err)
	}
	listening, configured := remoteAccessState(status)
	switch {
	case listening && opts.listen == "":
		step("Remote access: already on")
	default:
		step("Remote access: turning it on")
		args := []string{"remote", "enable"}
		switch {
		case opts.listen != "":
			args = append(args, opts.listen)
		case configured != "":
			// Set before but not listening (say the daemon is not
			// running): keep the address rather than detect another.
			args = append(args, configured)
		}
		if opts.yes {
			args = append(args, "--yes")
		}
		if err := ssh.run(remoteAgtd(args...)); err != nil {
			return fmt.Errorf("could not turn on remote access on %s: %w", target, err)
		}
	}

	switch {
	case opts.noPair:
		step("Installed; not paired (--no-pair)")
		fmt.Printf("\nTo pair later, run `agtd remote pair` on the server and `agt host add %s ADDRESS --code CODE` here.\n", name)
		return nil
	case paired:
		step("Pairing: `%s` is already in this machine's hosts (%s)", name, existing.Address)
		fmt.Printf("\n✓ The agt server on `%s` is up to date. Try: agt --host %s ls\n", name, name)
		return nil
	}

	step("Pairing this machine with it as `%s`", name)
	if err := a.pairOverSSH(ssh, target, name, opts.address); err != nil {
		return err
	}
	fmt.Printf("\nTry: agt --host %s new NAME\n", name)
	return nil
}

// remoteAccessState reads `agtd remote status`: whether the server
// listens, and otherwise the listen address configured, if any.
func remoteAccessState(status string) (listening bool, configured string) {
	for _, line := range strings.Split(status, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "remote access: listening on ") {
			return true, ""
		}
		if rest, ok := strings.CutPrefix(line, "remote access: configured on "); ok {
			addr, _, _ := strings.Cut(rest, " ")
			return false, strings.TrimSuffix(addr, ";")
		}
	}
	return false, ""
}

// pairOverSSH opens a pairing window on the server with `agtd remote pair`,
// reads its code, and pairs with it as `agt host add NAME ADDRESS --code`
// would. The remote command gets a terminal, so if anything here fails and
// ssh goes away it is hung up on, which closes the window at once.
func (a *app) pairOverSSH(ssh *sshSession, target sshTarget, name, address string) error {
	cmd := ssh.command("-tt", remoteAgtd("remote", "pair"))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			cmd.Process.Kill()
		}
	}
	defer func() {
		stop()
		<-done
	}()

	var seen bytes.Buffer
	type result struct {
		p   pairingPrompt
		err error
	}
	prompted := make(chan result, 1)
	out := bufio.NewReader(stdout)
	go func() {
		p, err := readPairingPrompt(out, &seen)
		prompted <- result{p, err}
		// Drain the rest so the remote command never blocks writing, and
		// reap it.
		io.Copy(io.Discard, out)
		done <- cmd.Wait()
	}()
	var r result
	select {
	case r = <-prompted:
	case <-time.After(30 * time.Second):
		stop()
		r = <-prompted
		if r.err == nil {
			r.err = errors.New("`agtd remote pair` did not show a code in time")
		}
	}
	if r.err != nil {
		return fmt.Errorf("%w:\n%s", r.err, indent(seen.String()))
	}
	if address == "" {
		address = dialAddress(r.p.address, target)
	}
	id, err := loadClientIdentity(a.paths)
	if err != nil {
		return err
	}
	pairedHost, err := a.pair(address, id, r.p.code)
	if err != nil {
		return fmt.Errorf("%w\n(the server listens where `agtd remote status` says; if this machine reaches it at another address, pass --address)", err)
	}
	if err := a.addPaired(name, address, pairedHost.Fingerprint, transport.Host{}, false); err != nil {
		return err
	}
	// The server authorized this machine before answering; give its pair
	// command a moment to say so and end by itself.
	select {
	case err := <-done:
		done <- err
	case <-time.After(5 * time.Second):
	}
	return nil
}

func indent(s string) string {
	s = strings.TrimRight(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	return "    " + strings.ReplaceAll(s, "\n", "\n    ")
}

package cli

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestParseSSHTarget(t *testing.T) {
	for _, tc := range []struct {
		in, dest, port, str string
	}{
		{"ssh://devbox", "devbox", "", "ssh://devbox"},
		{"ssh://me@devbox", "me@devbox", "", "ssh://me@devbox"},
		{"ssh://me@devbox:2222", "me@devbox", "2222", "ssh://me@devbox:2222"},
		{"ssh://me@203.0.113.7/", "me@203.0.113.7", "", "ssh://me@203.0.113.7"},
		{"ssh://[2001:db8::1]:22", "2001:db8::1", "22", "ssh://2001:db8::1:22"},
		{"me@devbox", "me@devbox", "", "ssh://me@devbox"},
		{"devbox.example.com", "devbox.example.com", "", "ssh://devbox.example.com"},
	} {
		got, err := parseSSHTarget(tc.in)
		if err != nil || got.destination() != tc.dest || got.port != tc.port {
			t.Errorf("parseSSHTarget(%q) = %+v, %v", tc.in, got, err)
		}
	}
	for _, bad := range []string{"", "ssh://", "http://devbox", "ssh://devbox/srv", "ssh://me:pw@devbox", "ssh://-oProxyCommand=x", "ssh://-x@devbox", "ssh://devbox?x=1"} {
		if got, err := parseSSHTarget(bad); err == nil {
			t.Errorf("parseSSHTarget(%q) = %+v, want an error", bad, got)
		}
	}
}

func TestHostNameFrom(t *testing.T) {
	for in, want := range map[string]string{
		"devbox":                "devbox",
		"DevBox.example.com":    "devbox",
		"my_box":                "my-box",
		"ip-10-0-0-1.ec2":       "ip-10-0-0-1",
		"203.0.113.7":           "",
		"2001:db8::1":           "",
		"local":                 "", // reserved
		"__":                    "",
		strings.Repeat("a", 70): strings.Repeat("a", 64),
	} {
		if got := hostNameFrom(in); got != want {
			t.Errorf("hostNameFrom(%q) = %q, want %q", in, got, want)
		}
	}
}

// The remote command lines are run by sh as a remote login shell would:
// each argument must arrive intact, however it is quoted.
func TestRemoteCommandQuoting(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	home := t.TempDir()
	// A stand-in agtd that prints its arguments, one per line.
	bin := home + "/.local/bin"
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done\n"
	if err := os.WriteFile(bin+"/agtd", []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	args := []string{"remote", "enable", "it's here", `$HOME "x"`, "--yes"}
	cmd := exec.Command(sh, "-c", remoteAgtd(args...))
	cmd.Env = []string{"HOME=" + home, "SHELL=" + sh, "PATH=/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got := strings.Split(strings.TrimRight(string(out), "\n"), "\n"); strings.Join(got, "|") != strings.Join(args, "|") {
		t.Errorf("agtd got %q, want %q", got, args)
	}

	if got := remoteInstall("0.2.1"); !strings.Contains(got, "AGTD_VERSION=0.2.1 bash") || !strings.Contains(got, installScriptURL) {
		t.Errorf("remoteInstall: %s", got)
	}
}

func TestReadPairingPrompt(t *testing.T) {
	out := "Pairing code: 123-456-789\r\n\r\nOn the machine you connect from, run:\r\n  agt host add devbox 100.64.0.5:7433 --code 123-456-789\r\n\r\nWaiting until 12:00:00 (Ctrl-C to cancel)...\r\n"
	var seen bytes.Buffer
	p, err := readPairingPrompt(bufio.NewReader(strings.NewReader(out)), &seen)
	if err != nil || p.code != "123-456-789" || p.address != "100.64.0.5:7433" {
		t.Errorf("got %+v, %v", p, err)
	}
	// Without the instructions line the code is still enough.
	p, err = readPairingPrompt(bufio.NewReader(strings.NewReader("Pairing code: 1\nWaiting until x\n")), &seen)
	if err != nil || p.code != "1" || p.address != "" {
		t.Errorf("got %+v, %v", p, err)
	}
	seen.Reset()
	if _, err := readPairingPrompt(bufio.NewReader(strings.NewReader("agtd: remote access is off\n")), &seen); err == nil || seen.String() != "agtd: remote access is off\n" {
		t.Errorf("no code: %v, saw %q", err, seen.String())
	}
}

func TestDialAddress(t *testing.T) {
	target := sshTarget{host: "devbox.example.com"}
	for advertised, want := range map[string]string{
		"100.64.0.5:7433": "100.64.0.5:7433",
		"[fd7a::1]:7433":  "[fd7a::1]:7433",
		"ADDRESS:7500":    "devbox.example.com:7500",
		"0.0.0.0:7433":    "devbox.example.com:7433",
		"[::]:9000":       "devbox.example.com:9000",
		"":                "devbox.example.com:7433",
	} {
		if got := dialAddress(advertised, target); got != want {
			t.Errorf("dialAddress(%q) = %q, want %q", advertised, got, want)
		}
	}
}

func TestRemoteAccessState(t *testing.T) {
	for status, want := range map[string]struct {
		listening  bool
		configured string
	}{
		"remote access: listening on 100.64.0.5:7433\nkey: SHA256:x\n":                     {true, ""},
		"remote access: off (turn it on with `agtd remote enable`)\n":                      {false, ""},
		"remote access: configured on 10.0.0.2:7433; agtd is not running\n":                {false, "10.0.0.2:7433"},
		"remote access: configured on [fd7a::1]:7433 but not listening: no such address\n": {false, "[fd7a::1]:7433"},
	} {
		if l, c := remoteAccessState(status); l != want.listening || c != want.configured {
			t.Errorf("%q: %v %q", status, l, c)
		}
	}
}

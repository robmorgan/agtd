package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agtd.sh/internal/protocol"
)

// createWithPrompt creates a session of agent over a control stream, which
// negotiates initial-prompt, with prompt as its first prompt.
func (h *harness) createWithPrompt(name, agent, prompt string) *protocol.Response {
	h.t.Helper()
	c := h.control()
	if !c.features.Has(protocol.CapInitialPrompt) {
		h.t.Fatalf("initial-prompt not negotiated: %v", c.welcome.Capabilities)
	}
	c.send(1, &protocol.Request{CreateSession: &protocol.CreateSession{Cwd: h.cwd, Name: &name, Agent: agent, Prompt: []byte(prompt)}})
	_, resp := c.read()
	return resp
}

// promptFiles are the initial prompts waiting in the sessions directory.
func (h *harness) promptFiles() []string {
	files, _ := filepath.Glob(filepath.Join(h.paths.SessionsDir, "*.prompt"))
	return files
}

// A session created with a prompt gets it once its program is ready, with
// no client attached, and the file that carried it to the worker is gone.
func TestCreateWithPrompt(t *testing.T) {
	h := newHarness(t)
	resp := h.createWithPrompt("prompted", "sh", "run the tests")
	if resp.CreateSession == nil {
		t.Fatalf("create: %#v", resp.Error)
	}
	id := resp.CreateSession.SessionID
	h.eventually("the prompt to reach the agent", func() bool { return strings.Contains(h.history(id), "got:run the tests") })
	if files := h.promptFiles(); len(files) != 0 {
		t.Fatalf("prompt files left behind: %v", files)
	}
}

func TestCreateRefusesBadPrompts(t *testing.T) {
	h := newHarness(t)
	resp := h.createWithPrompt("big", "sh", strings.Repeat("x", protocol.MaxInitialPrompt+1))
	if resp.Error == nil || !strings.Contains(resp.Error.Message, "initial prompt") {
		t.Fatalf("oversized prompt: %#v", resp)
	}
	c := h.control()
	c.send(1, &protocol.Request{CreateSession: &protocol.CreateSession{
		Clone: &protocol.CloneWorkspace{Workspace: "w", URL: "git@example.com:r", Path: filepath.Join(h.cwd, "r")}, Prompt: []byte("hi"),
	}})
	if _, resp := c.read(); resp.Error == nil || !strings.Contains(resp.Error.Message, "no initial prompt") {
		t.Fatalf("clone with a prompt: %#v", resp)
	}
}

// waitingClaude stands in for an agent the worker knows (so it waits for
// its word rather than falling back): it reports a dialog until a file
// named go appears in its directory, then says it is idle.
const waitingClaude = `
[agents.claude]
command = "/bin/sh"
args = ["-c", '''stty -echo
printf '\033]7501;state=blocked:kind=permission:app=claude-code\033\\'
echo trust-this-folder
while [ ! -e go ]; do sleep 0.05; done
printf '\033]7501;state=idle:app=claude-code\033\\'
IFS= read -r l
echo "got:$l"
sleep 30''']
`

// A prompt still waiting for the program crosses a live handoff, and the
// new image delivers it.
func TestHandoffKeepsTheInitialPrompt(t *testing.T) {
	h := newHarnessWithConfig(t, waitingClaude)
	resp := h.createWithPrompt("waiting", "claude", "after the upgrade")
	if resp.CreateSession == nil {
		t.Fatalf("create: %#v", resp.Error)
	}
	id := resp.CreateSession.SessionID
	h.eventually("the dialog", func() bool { return strings.Contains(h.history(id), "trust-this-folder") })

	results := h.handoff(nextBinary(t))
	if len(results) != 1 || results[0].HandedOff == nil {
		t.Fatalf("handoff results = %+v", results)
	}
	if err := os.WriteFile(filepath.Join(h.cwd, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.eventually("the prompt to reach the agent", func() bool { return strings.Contains(h.history(id), "got:after the upgrade") })
}

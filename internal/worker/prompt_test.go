package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agtd.sh/internal/protocol"
	"agtd.sh/internal/session"
)

// fastPrompt shortens the initial prompt's waits for a test. Like
// fastActivity, call it before the worker starts.
func fastPrompt(t *testing.T) {
	saved := []time.Duration{promptSettle, promptFallback, promptStatusWait, promptConfirm}
	promptSettle, promptFallback, promptStatusWait, promptConfirm = 50*time.Millisecond, 300*time.Millisecond, time.Second, 200*time.Millisecond
	t.Cleanup(func() {
		promptSettle, promptFallback, promptStatusWait, promptConfirm = saved[0], saved[1], saved[2], saved[3]
	})
}

// startWorkerPrompt starts a worker for agent running script, with prompt
// as its initial prompt passed the way the daemon passes it: in a file.
func startWorkerPrompt(t *testing.T, agent, script, prompt string) *harness {
	t.Helper()
	dir, err := os.MkdirTemp("", "agtd-prompt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	file := filepath.Join(dir, "p.prompt")
	if err := os.WriteFile(file, []byte(prompt), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startWorkerEdit(t, script, func(a *Args) { a.AgentName, a.PromptFile = agent, file })
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("the prompt file outlived the worker's start: %v", err)
	}
	return h
}

// A known agent that reports status gets the prompt only once it says it
// is idle: not while it says it is working. The program here turns on
// bracketed paste as it reports idle, so a prompt sent any earlier would
// arrive without the paste markers.
func TestInitialPromptWaitsForIdle(t *testing.T) {
	fastActivity(t)
	fastPrompt(t)
	h := startWorkerPrompt(t, "claude", `stty -echo
printf '\033]7501;state=working:app=claude-code\033\\'
echo starting
sleep 1
printf '\033[?2004h\033]7501;state=idle:app=claude-code\033\\'
echo ready
IFS= read -r l
printf 'got:%s\n' "$l" | cat -v
sleep 30`, "fix the tests")
	c := h.attach(protocol.Geometry{Cols: 80, Rows: 24})
	c.expectOutput("got:^[[200~fix the tests^[[201~\r")
	h.eventually("the delivery to be recorded", func() bool {
		evs := h.events(session.EventPromptDelivered)
		return len(evs) == 1 && strings.Contains(evs[0], "idle")
	})
}

// A known agent blocked on a dialog keeps the prompt however long it
// waits, past the fallback for unknown programs: typing it in could answer
// the dialog. It goes in once the program reports idle.
func TestInitialPromptWaitsOutABlock(t *testing.T) {
	fastActivity(t)
	fastPrompt(t)
	h := startWorkerPrompt(t, "claude", `stty -echo
printf '\033]7501;state=blocked:kind=permission:app=claude-code\033\\'
echo trust-this-folder
while [ ! -e go ]; do sleep 0.05; done
printf '\033]7501;state=idle:app=claude-code\033\\'
IFS= read -r l
echo "got:$l"
sleep 30`, "hello")
	c := h.attach(protocol.Geometry{Cols: 80, Rows: 24})
	// Printed before the attach, it is in the snapshot, not the output.
	if !strings.Contains(string(c.snapshot), "trust-this-folder") {
		c.expectOutput("trust-this-folder")
	}
	time.Sleep(4 * promptFallback)
	if evs := h.events(session.EventPromptDelivered); len(evs) != 0 {
		t.Fatalf("prompt delivered to a blocked program: %v", evs)
	}
	rec, err := h.store.GetSession(h.sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rec.Cwd, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c.expectOutput("got:hello")
	h.eventually("the delivery to be recorded", func() bool { return len(h.events(session.EventPromptDelivered)) == 1 })
}

// A program the worker knows nothing about, reporting no status, gets the
// prompt as soon as its input field is on the screen (a shell's cursor
// line counts), exactly once.
func TestInitialPromptAtTheField(t *testing.T) {
	fastActivity(t)
	fastPrompt(t)
	h := startWorkerPrompt(t, "sh", `stty -echo; echo ready
while IFS= read -r l; do echo "got:$l"; done`, "run it")
	c := h.attach(protocol.Geometry{Cols: 80, Rows: 24})
	c.expectOutput("got:run it")
	h.eventually("the delivery to be recorded", func() bool {
		evs := h.events(session.EventPromptDelivered)
		return len(evs) == 1 && strings.Contains(evs[0], "input field")
	})
	// Later output and ticks deliver nothing more.
	h.sendInput("after\r")
	c.expectOutput("got:after")
	time.Sleep(4 * promptFallback)
	if evs := h.events(session.EventPromptDelivered); len(evs) != 1 {
		t.Fatalf("delivery events = %v", evs)
	}
}

// With no field to find either (the cursor hidden), an unknown program
// gets the prompt once its output has settled after the fallback wait.
func TestInitialPromptFallback(t *testing.T) {
	fastActivity(t)
	fastPrompt(t)
	h := startWorkerPrompt(t, "sh", `stty -echo; printf '\033[?25l'; echo ready
IFS= read -r l; echo "got:$l"; sleep 30`, "run it")
	c := h.attach(protocol.Geometry{Cols: 80, Rows: 24})
	c.expectOutput("got:run it")
	h.eventually("the delivery to be recorded", func() bool {
		evs := h.events(session.EventPromptDelivered)
		return len(evs) == 1 && strings.Contains(evs[0], "settled")
	})
}

// The prompt file is checked: an oversized one fails the session's start.
func TestReadPromptFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "p")
	if err := os.WriteFile(file, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := readPromptFile(file); err != nil || string(got) != "hi" {
		t.Fatalf("readPromptFile = %q, %v", got, err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("file kept: %v", err)
	}
	if err := os.WriteFile(file, make([]byte, protocol.MaxInitialPrompt+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPromptFile(file); err == nil {
		t.Fatal("oversized prompt accepted")
	}
}

// claudeBoxScript draws a Claude Code style input box (rules around a ❯ row)
// with the cursor in it, so the field rules find a field.
const claudeBoxScript = `stty -echo
r=$(printf '%080d' 0 | tr 0 '-')
printf '\033[H\033[2J%s\r\n\342\235\257 \r\n%s\033[2;3H' "$r" "$r"
`

// An agent known to report status gets the prompt on its word, not when
// its field appears: Claude Code draws the field before it handles Enter.
func TestInitialPromptWaitsForAReportingAgentsWord(t *testing.T) {
	fastActivity(t)
	fastPrompt(t)
	h := startWorkerPrompt(t, "claude", claudeBoxScript+`while [ ! -e go ]; do sleep 0.05; done
printf '\033]7501;state=idle:app=claude-code\033\\'
IFS= read -r l
printf '\033[H\033[2Jgot:%s\n' "$l"
sleep 30`, "hello")
	c := h.attach(protocol.Geometry{Cols: 80, Rows: 24})
	// The screen holds a field (the next test delivers at it).
	time.Sleep(promptStatusWait / 2)
	if evs := h.events(session.EventPromptDelivered); len(evs) != 0 {
		t.Fatalf("prompt delivered at the field, before the agent's word: %v", evs)
	}
	rec, err := h.store.GetSession(h.sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rec.Cwd, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c.expectOutput("got:hello")
	h.eventually("the delivery to be recorded", func() bool {
		evs := h.events(session.EventPromptDelivered)
		return len(evs) == 1 && strings.Contains(evs[0], "idle")
	})
}

// One that never reports (an older version) gets it at the field once
// promptStatusWait has passed.
func TestInitialPromptAtAReportingAgentsFieldAfterAWait(t *testing.T) {
	fastActivity(t)
	fastPrompt(t)
	start := time.Now()
	h := startWorkerPrompt(t, "claude", claudeBoxScript+`IFS= read -r l
printf '\033[H\033[2Jgot:%s\n' "$l"
sleep 30`, "hello")
	c := h.attach(protocol.Geometry{Cols: 80, Rows: 24})
	c.expectOutput("got:hello")
	if waited := time.Since(start); waited < promptStatusWait {
		t.Fatalf("delivered after %v, before promptStatusWait", waited)
	}
	h.eventually("the delivery to be recorded", func() bool {
		evs := h.events(session.EventPromptDelivered)
		return len(evs) == 1 && strings.Contains(evs[0], "input field")
	})
}

// A program that loses the first Enter (pi, while it redraws) keeps the
// prompt in its field; the worker sees it there and presses Enter again.
func TestInitialPromptPressesEnterAgain(t *testing.T) {
	fastActivity(t)
	fastPrompt(t)
	h := startWorkerPrompt(t, "pi", claudeBoxScript+`IFS= read -r l
printf '\033[2;3H%s' "$l"
IFS= read -r l2
printf '\033[H\033[2Jgot:%s|%s\n' "$l" "$l2"
sleep 30`, "hello there")
	c := h.attach(protocol.Geometry{Cols: 80, Rows: 24})
	c.expectOutput("got:hello there|")
	h.eventually("the delivery to be recorded", func() bool {
		evs := h.events(session.EventPromptDelivered)
		return len(evs) == 1 && strings.Contains(evs[0], "2 Enters")
	})
}

// One that never takes it gets promptMaxEnters Enters and no more.
func TestInitialPromptGivesUpOnEnter(t *testing.T) {
	fastActivity(t)
	fastPrompt(t)
	h := startWorkerPrompt(t, "pi", claudeBoxScript+`n=0
while IFS= read -r l; do
  n=$((n+1))
  [ -n "$l" ] && t=$l
  printf '\033[1;1Hn=%d\033[2;3H%s' "$n" "$t"
done`, "stuck prompt")
	c := h.attach(protocol.Geometry{Cols: 80, Rows: 24})
	c.expectOutput(fmt.Sprintf("n=%d", promptMaxEnters))
	h.eventually("the give-up to be recorded", func() bool {
		evs := h.events(session.EventPromptDelivered)
		return len(evs) == 1 && strings.Contains(evs[0], "still in the input field")
	})
	time.Sleep(4 * promptConfirm)
	if strings.Contains(h.history(), fmt.Sprintf("n=%d", promptMaxEnters+1)) {
		t.Fatalf("more than %d Enters:\n%s", promptMaxEnters, h.history())
	}
}

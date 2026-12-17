package worker

import (
	"fmt"
	"os"
	"strings"
	"time"

	"agtd.sh/internal/db"
	"agtd.sh/internal/protocol"
	"agtd.sh/internal/session"
)

// The initial prompt (CapInitialPrompt).
//
// `agt new --prompt-file` creates a session with its first prompt, so a
// script, or someone about to close their laptop, need not wait for the
// agent to start before sending it. Typed at once, the prompt would reach
// the PTY before the program has drawn its input field or turned on
// bracketed paste, and be lost or mangled, so the worker holds it and
// submits it (compose.go, as `agt send-input --compose` would) once the
// program is ready for input. It is the daemon's, not the client's: the
// client may be gone by then.
//
// Ready means the program's output has been quiet for promptSettle, the
// agent (or a shell) holds the PTY's foreground, and:
//
//   - the program reports status (OSC 7501) and says it is idle or done:
//     never while it says it is working or blocked, so a trust or login
//     dialog is left for the user, however long it waits;
//   - or, reporting nothing, its input field is on the screen (field.go),
//     though for an agent known to report status (fieldProfile.
//     reportsStatus) only once promptStatusWait has passed without a
//     report: Claude Code draws its field before it handles Enter, and a
//     Codex dialog's first choice looks like a prompt row;
//   - or, for a program the worker has no field profile for (neither
//     signal can be relied on), it has printed something and been quiet
//     for promptSettle at least promptFallback after the worker started.
//
// A known agent that never gets ready keeps the prompt until the session
// ends: typing it into a dialog could answer the dialog.
//
// A program can draw its field a moment before it handles Enter, or lose
// one while it redraws (pi, measured), leaving the prompt typed but not
// submitted. So once the prompt is in and the screen has settled for
// promptConfirm, the worker looks again: if the program says it is working,
// or the prompt's opening words are no longer in the field, it went; if
// they are still there, the worker presses Enter again, at most
// promptMaxEnters times in all. An Enter goes only while the text sits
// unsent in the field, so it cannot submit anything else.
//
// The prompt is recorded as a prompt_delivered event once confirmed (or
// given up on), and crosses live handoffs while it waits
// (handoffState.Prompt); a worker that crashes before submitting it loses
// it.

var (
	// promptSettle is how long the program's output must have been quiet
	// before the prompt goes in: a program that has just drawn its field
	// may still be setting up its input handling.
	promptSettle = 500 * time.Millisecond
	// promptFallback is how long the worker waits before submitting to a
	// program it cannot otherwise tell is ready.
	promptFallback = 5 * time.Second
	// promptStatusWait is how long the worker waits for an agent known to
	// report status to say it is idle before it trusts the input field (an
	// older version that does not report, or reporting turned off).
	promptStatusWait = 15 * time.Second
	// promptConfirm is how long after an Enter the worker looks for the
	// prompt still in the field, and promptMaxEnters how many Enters it
	// sends in all.
	promptConfirm   = time.Second
	promptMaxEnters = 3
)

// initialPrompt is a prompt waiting for the program to be ready. It is
// owned by the owner goroutine.
type initialPrompt struct {
	text []byte
	// since is when the worker began holding it, for promptFallback.
	since time.Time
	// armed is whether a settle check is scheduled.
	armed bool
	// sent is when the last Enter went, zero until the prompt is in;
	// enters counts them, and reason is what showed the program was
	// ready.
	sent   time.Time
	enters int
	reason string
}

// holdPrompt makes text the prompt the worker submits once the program is
// ready. Run on the owner goroutine.
func (s *ownerState) holdPrompt(text []byte, since time.Time) {
	if len(text) == 0 {
		return
	}
	s.prompt = &initialPrompt{text: text, since: since}
	s.schedulePromptCheck()
}

// schedulePromptCheck checks the prompt again promptSettle from now, once
// however often output arrives meanwhile. Output, the activity tick and the
// timer all lead to checkPrompt, so a prompt waits at most about
// promptSettle past the moment it could go in.
func (s *ownerState) schedulePromptCheck() {
	if s.prompt == nil || s.prompt.armed || s.owner == nil {
		return
	}
	s.prompt.armed = true
	time.AfterFunc(promptSettle, func() {
		s.owner.post(func(s *ownerState) {
			if s.prompt != nil {
				s.prompt.armed = false
			}
			s.checkPrompt(time.Now())
		})
	})
}

// checkPrompt submits the prompt if the program is ready for it, or
// confirms one already sent.
func (s *ownerState) checkPrompt(now time.Time) {
	p := s.prompt
	if p == nil {
		return
	}
	if now.Sub(s.lastOutputAt) < promptSettle {
		s.schedulePromptCheck()
		return
	}
	if !p.sent.IsZero() {
		s.confirmPrompt(now)
		return
	}
	reason, ok := s.promptReady(now)
	if !ok {
		return
	}
	data, err := s.compose(p.text)
	if err != nil {
		fmt.Fprintf(os.Stderr, "session worker: dropped the initial prompt: %v\n", err)
		s.prompt = nil
		return
	}
	if err := s.writeInput(data); err != nil {
		// The input queue is full: the next check tries again.
		fmt.Fprintf(os.Stderr, "session worker: initial prompt not sent yet: %v\n", err)
		return
	}
	p.sent, p.enters, p.reason = now, 1, reason
	s.schedulePromptCheck()
}

// confirmPrompt checks that the prompt sent went, pressing Enter again
// while it sits in the field (see the top of this file).
func (s *ownerState) confirmPrompt(now time.Time) {
	p := s.prompt
	if now.Sub(p.sent) < promptConfirm {
		s.schedulePromptCheck()
		return
	}
	if !s.promptInField(p.text) {
		s.promptDelivered(now, "")
		return
	}
	if p.enters >= promptMaxEnters {
		s.promptDelivered(now, fmt.Sprintf("; still in the input field after %d Enters", p.enters))
		return
	}
	enter, err := s.compose(nil)
	if err == nil {
		err = s.writeInput(enter)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "session worker: initial prompt: Enter not sent yet: %v\n", err)
		return
	}
	p.sent = now
	p.enters++
	s.schedulePromptCheck()
}

// promptDelivered ends the prompt's life and records it, with note added
// to the summary.
func (s *ownerState) promptDelivered(now time.Time, note string) {
	p := s.prompt
	s.prompt = nil
	if p.enters > 1 && note == "" {
		note = fmt.Sprintf("; it took %d Enters", p.enters)
	}
	if s.activity != nil && s.activity.rec != nil {
		s.activity.rec.event(db.NewEvent{Kind: session.EventPromptDelivered, At: now,
			Summary: fmt.Sprintf("initial prompt submitted (%d bytes): %s%s", len(p.text), p.reason, note)})
	}
}

// promptInField reports whether text looks typed but unsent: the program
// does not say it is working or blocked, and its field holds the text's
// opening words, or a placeholder for a long paste ("[Pasted text #1 +40
// lines]"). Spaces are ignored, since a field wraps its text across rows.
func (s *ownerState) promptInField(text []byte) bool {
	if s.status != nil {
		if n := s.status.derive(); n != nil && n.activity != session.ActivityIdle && n.activity != session.ActivityDone {
			return false
		}
	}
	f, err := s.field()
	if err != nil || f == nil || !f.Found {
		return false
	}
	in := squeeze(strings.Join(f.Rows, ""))
	if strings.Contains(strings.ToLower(in), "[paste") {
		return true
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(text)), "\n")
	want := []rune(squeeze(first))
	if len(want) > 24 {
		want = want[:24]
	}
	return len(want) > 0 && strings.Contains(in, string(want))
}

// squeeze drops whitespace.
func squeeze(s string) string {
	return strings.Join(strings.Fields(s), "")
}

// promptReady reports whether the program is ready for the prompt, and
// what showed it (see the rules at the top of this file).
func (s *ownerState) promptReady(now time.Time) (string, bool) {
	if s.activity != nil && !s.activity.foregroundTakesText() {
		return "", false
	}
	if s.status != nil {
		if n := s.status.derive(); n != nil {
			switch n.activity {
			case session.ActivityIdle, session.ActivityDone:
				return "the program reported it was idle", true
			}
			return "", false
		}
	}
	prof, _ := s.fieldProfile()
	if prof.reportsStatus && now.Sub(s.prompt.since) < promptStatusWait {
		return "", false
	}
	if f, err := s.field(); err == nil && f != nil && f.Found {
		return "its input field was on the screen", true
	}
	if !knownFieldProfile(s.agentName, s.command) && s.outputBytes > 0 && now.Sub(s.prompt.since) >= promptFallback {
		return "its output had settled", true
	}
	return "", false
}

// readPromptFile reads the initial prompt the daemon wrote and removes the
// file: the prompt lives on in this worker's memory only.
func readPromptFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	_ = os.Remove(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read the initial prompt: %w", err)
	}
	if len(data) > protocol.MaxInitialPrompt {
		return nil, fmt.Errorf("the initial prompt is %d bytes, more than %d", len(data), protocol.MaxInitialPrompt)
	}
	return data, nil
}

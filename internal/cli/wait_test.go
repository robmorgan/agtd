package cli

import (
	"testing"

	"agtd.sh/internal/session"
)

func TestParseUntil(t *testing.T) {
	until, err := parseUntil("done, idle")
	if err != nil || len(until) != 2 || !until["done"] || !until["idle"] {
		t.Fatalf("got %v, %v", until, err)
	}
	for _, bad := range []string{"", "finished", "done,", "waiting"} {
		if _, err := parseUntil(bad); err == nil {
			t.Fatalf("parseUntil(%q) succeeded", bad)
		}
	}
	// Blocked, error and exited end any wait; idle and working only one
	// that asked for them.
	for state, want := range map[string]bool{"done": true, "blocked": true, "error": true, "exited": true, "idle": false, "working": false, "waiting": false} {
		if got := waitEnds(map[string]bool{"done": true}, state); got != want {
			t.Fatalf("waitEnds(done, %s) = %v", state, got)
		}
	}
}

func TestWaitResult(t *testing.T) {
	until := map[string]bool{"done": true}
	rec := demo("fix")
	rec.UID = "u1"
	if res := recordResult(&rec, until); res.state != "working" || res.reached {
		t.Fatalf("a program that reports nothing: %+v", res)
	}

	msg, summary := "Deployed", "done: Deployed"
	rec.Activity, rec.StatusMsg, rec.AttentionSummary = session.ActivityDone, &msg, &summary
	res := recordResult(&rec, until)
	if res.state != "done" || !res.reached || res.message != summary || res.status() != 0 {
		t.Fatalf("done: %+v", res)
	}
	if got := waitJSON("fix", "devbox", res); got != `{"session":"fix","host":"devbox","uid":"u1","state":"done","reached":true,"timed_out":false,"message":"done: Deployed"}` {
		t.Fatalf("json: %s", got)
	}

	rec.Activity = session.ActivityBlocked
	if res := recordResult(&rec, until); res.status() != exitWaitBlocked {
		t.Fatalf("blocked: %+v", res)
	}
	rec.Activity = session.ActivityError
	if res := recordResult(&rec, until); res.status() != exitWaitError {
		t.Fatalf("error: %+v", res)
	}

	// An ended session is exited whatever its last activity was.
	code := int32(2)
	rec.Status, rec.ExitCode = session.StatusFailed, &code
	res = recordResult(&rec, until)
	if res.state != "exited" || res.status() != exitWaitExited || res.message != "exit code 2" {
		t.Fatalf("exited: %+v", res)
	}
	if res := recordResult(&rec, map[string]bool{"exited": true}); res.status() != 0 {
		t.Fatalf("awaited exit: %+v", res)
	}
	res.timedOut = true
	if res.status() != exitWaitTimeout {
		t.Fatalf("timeout: %+v", res)
	}
}

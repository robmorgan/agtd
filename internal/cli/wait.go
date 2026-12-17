package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"agtd.sh/internal/protocol"
	"agtd.sh/internal/session"
	"agtd.sh/internal/transport"
)

// `agt wait`: block until a session reaches a state, for scripts and bots
// that would otherwise poll `agt status`.
//
// It is built on the events stream, so nothing is polled and nothing is
// missed: the newest event id is read first, then the session's record,
// then events after that id are followed. A state the session passed
// through counts even if it has moved on since (a `done` that someone
// attached acknowledged a moment later, say), because its event is still
// in the stream.
//
// The wait ends when the session reaches a state named by --until, and
// also when it reaches one it cannot leave by itself: blocked (it needs
// the user), error, or exited. The exit status says which (see the
// exitWait constants), so a script can tell "finished" from "stuck".
//
// A lost stream is resumed after the last event seen, like `agt events
// --follow`. The record is read again a second into the wait and every
// waitResync after that, which is what notices a session that was removed (its events go with it) or
// recreated under the same name (another UID).

// Exit statuses of `agt wait`, besides 0 (an awaited state was reached),
// 1 (the wait itself failed) and 2 (usage).
const (
	exitWaitBlocked = 3   // blocked on the user, and that was not awaited
	exitWaitError   = 4   // the program reported an error, not awaited
	exitWaitExited  = 5   // the session ended or is gone, not awaited
	exitWaitTimeout = 124 // --timeout ran out, as timeout(1) reports it
)

// waitResync is how often a wait reads the session's record again while no
// event arrives. The first time comes after waitFirstResync: a worker
// writes an event and then the activity it brought, so a wait that starts
// between the two has the event behind its cursor and a record that does
// not show it yet.
const (
	waitFirstResync = time.Second
	waitResync      = 30 * time.Second
)

// waitStates are the states --until accepts.
var waitStates = []string{"working", "idle", "blocked", "done", "error", "exited"}

// exitError ends the command with a status of its own. The command has
// already said what happened; Main prints nothing more.
type exitError struct{ code int }

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }

type waitOptions struct {
	until   string
	timeout time.Duration
	json    bool
}

// waitResult is where a wait ended.
type waitResult struct {
	uid string
	// state is the session's state: the one that ended the wait, or with
	// timedOut the last one known.
	state    string
	message  string
	exitCode *int32
	// reached: state is one --until named.
	reached  bool
	timedOut bool
	// gone: the session was removed or recreated while waiting.
	gone bool
}

func (r *waitResult) status() int {
	switch {
	case r.timedOut:
		return exitWaitTimeout
	case r.reached:
		return 0
	case r.state == "blocked":
		return exitWaitBlocked
	case r.state == "error":
		return exitWaitError
	}
	return exitWaitExited
}

// parseUntil parses --until: one or more states, comma-separated.
func parseUntil(v string) (map[string]bool, error) {
	until := map[string]bool{}
	for _, name := range strings.Split(v, ",") {
		name = strings.TrimSpace(name)
		known := false
		for _, s := range waitStates {
			known = known || s == name
		}
		if !known {
			return nil, fmt.Errorf("--until takes %s (comma-separated), not `%s`", strings.Join(waitStates, ", "), name)
		}
		until[name] = true
	}
	return until, nil
}

// waitEnds reports whether a wait for until ends in state.
func waitEnds(until map[string]bool, state string) bool {
	return until[state] || state == "blocked" || state == "error" || state == "exited"
}

func (a *app) wait(id string, opts waitOptions, out io.Writer) error {
	until, err := parseUntil(opts.until)
	if err != nil {
		return usageError{err}
	}
	if opts.timeout < 0 {
		return usageError{errors.New("--timeout must not be negative")}
	}
	c, err := a.connect([]*string{&id}, "", nil)
	if err != nil {
		return err
	}
	w, err := c.welcome()
	if err != nil {
		return err
	}
	if !protocol.HasCapability(w.Capabilities, protocol.CapEvents) {
		return errors.New("this agtd does not record events; upgrade it (`agt daemon upgrade`)")
	}
	ctx := context.Background()
	if opts.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.timeout)
		defer cancel()
	}
	res, err := c.waitFor(ctx, id, until)
	if err != nil {
		return err
	}
	name := id
	if host := c.remoteName(); host != "" {
		name = host + "/" + id
	}
	name = escapeControls(name)
	if opts.json {
		fmt.Fprintln(out, waitJSON(id, c.remoteName(), res))
	} else if res.message != "" {
		fmt.Fprintf(out, "%s  %s\n", res.state, escapeControls(res.message))
	} else {
		fmt.Fprintln(out, res.state)
	}
	switch {
	case res.timedOut:
		fmt.Fprintf(os.Stderr, "agt wait: timed out after %s; %s is %s\n", opts.timeout, name, res.state)
	case res.reached:
		return nil
	case res.gone:
		fmt.Fprintf(os.Stderr, "agt wait: %s was removed\n", name)
	default:
		fmt.Fprintf(os.Stderr, "agt wait: %s is %s, not %s\n", name, res.state, opts.until)
	}
	return exitError{res.status()}
}

func waitJSON(id, host string, res *waitResult) string {
	v := struct {
		Session  string `json:"session"`
		Host     string `json:"host,omitempty"`
		UID      string `json:"uid,omitempty"`
		State    string `json:"state"`
		Reached  bool   `json:"reached"`
		TimedOut bool   `json:"timed_out"`
		Message  string `json:"message,omitempty"`
		ExitCode *int32 `json:"exit_code,omitempty"`
	}{id, host, res.uid, res.state, res.reached, res.timedOut, res.message, res.exitCode}
	data, _ := json.Marshal(v)
	return string(data)
}

// waitState is the state `agt wait` sees in a session's record. A live
// session whose program reports nothing is working, as it is everywhere
// else.
func waitState(rec *session.Record) string {
	switch rec.Status {
	case session.StatusCreating, session.StatusRunning:
	default:
		return "exited"
	}
	if rec.Activity == session.ActivityUnknown {
		return "working"
	}
	return string(rec.Activity)
}

func recordResult(rec *session.Record, until map[string]bool) *waitResult {
	res := &waitResult{uid: rec.UID, state: waitState(rec)}
	res.reached = until[res.state]
	switch res.state {
	case "exited":
		res.exitCode = rec.ExitCode
		if rec.ExitCode != nil {
			res.message = fmt.Sprintf("exit code %d", *rec.ExitCode)
		}
	case "blocked", "done", "error":
		if rec.AttentionSummary != nil {
			res.message = *rec.AttentionSummary
		}
		if rec.StatusMsg != nil && res.message == "" {
			res.message = *rec.StatusMsg
		}
	}
	return res
}

// eventWaitState is the state an event says the session entered, for the
// kinds that say one. Endings are not here: the record is read for them,
// since it has the exit code and tells a recreated session apart.
func eventWaitState(kind session.EventKind) (string, bool) {
	switch kind {
	case session.EventWorking, session.EventIdle, session.EventBlocked, session.EventDone, session.EventError:
		return string(kind), true
	}
	return "", false
}

// errWaitStop ends the events stream from its callback: the wait is over,
// or the record has to be read.
var errWaitStop = errors.New("wait: stop following")

// waitSession reads the session's record. A *daemonRefusal means the
// daemon answered that it cannot (the session does not exist).
func (c *client) waitSession(ctx context.Context, id string) (*session.Record, error) {
	rctx, cancel := context.WithTimeout(ctx, c.controlTimeout()+c.requestTimeout())
	defer cancel()
	resp, err := c.requestCtx(rctx, &protocol.Request{GetSession: &protocol.SessionRef{SessionID: id}})
	switch {
	case err != nil:
		return nil, err
	case resp.Error != nil:
		return nil, &daemonRefusal{resp.Error.Message}
	case resp.Session == nil:
		return nil, &daemonRefusal{fmt.Sprintf("unexpected response: %s", describeResponse(resp))}
	}
	return resp.Session, nil
}

// waitFor waits until the session's state ends a wait for until (see
// waitEnds) or ctx does. Only a failure that waiting cannot outlast is an
// error: no such session at the start, or a daemon that refuses this
// client. One goroutine does all of it.
func (c *client) waitFor(ctx context.Context, id string, until map[string]bool) (*waitResult, error) {
	// The cursor before the record: an event recorded between the two is
	// then seen twice (in the record and in the stream), never missed.
	resp, err := c.callCtx(ctx, &protocol.Request{ListEvents: &protocol.ListEvents{SessionID: &id, Limit: 1}},
		func(r *protocol.Response) bool { return r.Events != nil })
	if err != nil {
		return nil, err
	}
	var cursor uint64
	if events := *resp.Events; len(events) > 0 {
		cursor = events[len(events)-1].ID
	}
	rec, err := c.waitSession(ctx, id)
	if err != nil {
		return nil, err
	}
	res := recordResult(rec, until)
	uid := rec.UID

	delay := time.Duration(0)
	resyncAfter := waitFirstResync
	for !waitEnds(until, res.state) {
		// Follow events until one ends the wait, one says the record
		// changed in a way worth reading, or it is time to read it anyway.
		sctx, cancel := context.WithTimeout(ctx, resyncAfter)
		resyncAfter = waitResync
		ended := false
		streamErr := c.streamEventsCtx(sctx, cursor, &id, func(ev session.Event) error {
			cursor = ev.ID
			delay = 0
			state, ok := eventWaitState(ev.Kind)
			if !ok {
				switch ev.Kind {
				case session.EventCreated, session.EventExited, session.EventKilled, session.EventFailed,
					session.EventWorkerLost, session.EventRecovered:
					return errWaitStop
				}
				return nil
			}
			res = &waitResult{uid: uid, state: state, message: ev.Summary, reached: until[state]}
			if waitEnds(until, state) {
				ended = true
				return errWaitStop
			}
			return nil
		})
		resync := sctx.Err() != nil
		cancel()
		if ended {
			break
		}
		if ctx.Err() != nil {
			res.timedOut = true
			break
		}
		if transport.IsKeyRefused(streamErr) {
			return nil, streamErr
		}

		rec, err := c.waitSession(ctx, id)
		var refused *daemonRefusal
		switch {
		case ctx.Err() != nil:
			res.timedOut = true
		case errors.As(err, &refused), err == nil && uid != "" && rec.UID != uid:
			// Removed, or removed and created again: the session waited
			// for is no more.
			res = &waitResult{uid: uid, state: "exited", gone: true}
		case transport.IsKeyRefused(err):
			return nil, err
		case err != nil:
			// The daemon is restarting or the network is away; the
			// session carries on, and so does the wait.
			if delay == 0 {
				fmt.Fprintf(os.Stderr, "agt wait: %v; retrying\n", err)
			}
		default:
			res = recordResult(rec, until)
			if resync || errors.Is(streamErr, errWaitStop) || waitEnds(until, res.state) {
				continue
			}
		}
		if res.timedOut || res.gone {
			break
		}
		// The stream or the request failed: back off before the next try.
		delay = min(max(2*delay, eventsFirstRetry), eventsMaxRetry)
		c.close()
		select {
		case <-ctx.Done():
			res.timedOut = true
		case <-time.After(delay):
		}
		if res.timedOut {
			break
		}
	}
	res.reached = !res.timedOut && !res.gone && until[res.state]
	return res, nil
}

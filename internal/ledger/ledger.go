// Package ledger keeps a running total of what gcost let run, so many cheap commands can't add up
// to a large bill unseen. It is a local append-only JSON-lines file: each command is one record,
// and each later change of state is another record with the same id. Nothing is ever rewritten.
//
// It works like a card authorisation. Before a command runs, gcost places a hold for its cost,
// which counts toward the budget at once. When the command has run, the hold is confirmed (ran or
// failed, both count). A hold that is never confirmed (the person denied the command, or it never
// ran) expires after GCOST_HOLD_TTL (15 minutes) and stops counting. Pure estimates (--no-hold)
// are never recorded.
package ledger

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// State of a recorded command.
type State string

const (
	Held      State = "held"      // a hold: counts until it's confirmed, cancelled or expires
	Ran       State = "ran"       // confirmed: ran and exited 0 (counts)
	Failed    State = "failed"    // confirmed: ran and exited non-zero (counts: it may have written part of its files)
	Cancelled State = "cancelled" // the hold was released (doesn't count)
	Declined  State = "declined"  // a person said no at gcost's prompt (counts for repetition, never for spend)
	// Requested: the wrapper needed a person's approval and nobody could be asked (an agent's
	// shell). `gcost approve <id>`, run by the person at a terminal, turns it into Approved and
	// places an approved hold for the command. Neither counts toward spend.
	Requested State = "requested"
	Approved  State = "approved"

	pending State = "pending" // older ledgers: read as a hold placed at its time
)

// Sources.
const (
	Wrapper = "wrapper" // gcost cp ... (hold, run, confirm in one process)
	Hook    = "hook"    // the Claude Code hook
	MCP     = "mcp"     // gcost mcp
	CLI     = "cli"     // gcost estimate (an agent without hooks confirms with gcost confirmed)
)

// Entry is one command and its latest state.
type Entry struct {
	ID       string     `json:"id"`
	Time     time.Time  `json:"time"`
	State    State      `json:"state"`
	Exit     *int       `json:"exit,omitempty"`
	Source   string     `json:"source,omitempty"` // set on the first record of an entry only
	Command  string     `json:"command,omitempty"`
	Bucket   string     `json:"bucket,omitempty"`
	Expected float64    `json:"expected,omitempty"`
	Worst    float64    `json:"worst,omitempty"`
	Runs     int        `json:"runs,omitempty"`    // how many runs this stands for (a loop over a literal list); 0 means 1
	Session  string     `json:"session,omitempty"` // the Claude Code session id, in hook mode
	Call     string     `json:"call,omitempty"`    // hash of session and shell line, to match the post hook
	ToolUse  string     `json:"toolUse,omitempty"` // Claude Code's tool_use_id, when it sends one
	Note     string     `json:"note,omitempty"`
	Expires  *time.Time `json:"expires,omitempty"` // when a hold lapses
	// Gate is what PlaceHold checks against the budget when larger than Expected (low confidence
	// or uncounted volume). Not stored.
	Gate float64 `json:"-"`
	// HoldFor lengthens a new hold beyond GCOST_HOLD_TTL (a command that may run long). Not stored:
	// Expires is.
	HoldFor time.Duration `json:"-"`
	OverOK  bool          `json:"overOK,omitempty"` // the person approved going over the budget for this hold
	// Files is how many local files the command was priced with (requests and approved holds):
	// an approval lapses if the command would now upload more.
	Files int64 `json:"files,omitempty"`
	// Reason is why a request needed the person (requests only).
	Reason string `json:"reason,omitempty"`

	Updated time.Time `json:"-"` // time of the latest state record
	// Running: a resource the command created, billed by the hour until a delete ends it.
	Running *Running `json:"running,omitempty"`
}

// Live reports a hold that still counts: placed, not confirmed or cancelled, not expired.
func (e Entry) Live(now time.Time) bool {
	return e.State == Held && e.Expires != nil && now.Before(*e.Expires)
}

// Unconfirmed reports a hold that expired without being confirmed or cancelled.
func (e Entry) Unconfirmed(now time.Time) bool { return e.State == Held && !e.Live(now) }

// Counts reports whether the entry counts toward spend at now: a live hold, or a confirmed run.
// A failed command counts too: gcloud may have copied 9,000 of 10,000 files before it failed, and
// those writes are billed. So does a wrapper's hold that was never confirmed: the wrapper holds
// only just before gcloud starts, so one left open means gcost or its script was killed (SIGKILL)
// while gcloud ran, or the run outlasted the hold.
func (e Entry) Counts(now time.Time) bool {
	return e.State == Ran || e.State == Failed || e.Live(now) || e.State == Held && e.Source == Wrapper
}

// HoldTTL is how long an unconfirmed hold counts: GCOST_HOLD_TTL (a duration), default 15
// minutes, longer than Claude Code's 10-minute limit on a Bash command.
func HoldTTL() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("GCOST_HOLD_TTL")); err == nil && d > 0 {
		return d
	}
	return 15 * time.Minute
}

// N is how many command runs the entry stands for.
func (e Entry) N() int {
	if e.Runs < 1 {
		return 1
	}
	return e.Runs
}

// Ledger is the file. Now is its clock (tests replace it).
type Ledger struct {
	Path string
	Now  func() time.Time
}

// Dir is $GCOST_HOME, or the user's config directory's gcost folder.
func Dir() (string, error) {
	if d := os.Getenv("GCOST_HOME"); d != "" {
		return d, nil
	}
	d, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "gcost"), nil
}

// Open returns the ledger at Dir()/ledger.jsonl. The file is created on the first write.
func Open() (*Ledger, error) {
	d, err := Dir()
	if err != nil {
		return nil, fmt.Errorf("no folder for gcost's ledger: %w", err)
	}
	return &Ledger{Path: filepath.Join(d, "ledger.jsonl"), Now: Clock}, nil
}

// Clock is the time now, or GCOST_NOW (RFC 3339) when set. GCOST_NOW exists for the integration
// tests, which run the built binary with a fixed clock; nobody else needs it.
func Clock() time.Time {
	if v := os.Getenv("GCOST_NOW"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			return t
		}
	}
	return time.Now()
}

// NewHoldID returns a short random id not used in entries: 6 hex characters, 8 if 6 keep
// colliding. It's random, not a hash of the command, so the same command twice gets two holds.
func NewHoldID(entries []Entry) string {
	taken := map[string]bool{}
	for _, e := range entries {
		taken[e.ID] = true
	}
	return newID(taken)
}

func newID(taken map[string]bool) string {
	for i := 0; ; i++ {
		n := 3
		if i >= 10 {
			n = 4
		}
		b := make([]byte, n)
		_, _ = rand.Read(b)
		if id := hex.EncodeToString(b); !taken[id] {
			taken[id] = true
			return id
		}
	}
}

// ReadAll returns every entry with its latest state, oldest first. A missing file is an empty
// ledger; a line that doesn't parse (a crash mid-write) is skipped. It reads the whole file: use
// it for summaries (gcost spend), not on every command.
func (l *Ledger) ReadAll() ([]Entry, error) {
	data, err := os.ReadFile(l.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return fold(data), nil
}

// LookBack is how far back Read looks: longer than the longest budget window (a month, 30 days),
// so every limit, burst and loop check sees all it needs. A session limit sees at most this far
// back too. GCOST_HOLD_TTL longer than this widens it.
const LookBack = 32 * 24 * time.Hour

// readChunk is how much Read reads at a time, from the end of the file backwards.
const readChunk = 256 << 10

// Read returns the entries of the last LookBack (and a little more), with their latest state,
// oldest first. It reads the file from the end backwards and stops once it passes LookBack, so a
// ledger years long costs no more per command than one a month long.
func (l *Ledger) Read() ([]Entry, error) {
	f, err := os.Open(l.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	back := LookBack
	if t := HoldTTL(); t > back {
		back = t
	}
	// Records are appended in time order (each write is stamped when it's made); a day's slack
	// covers clocks that stepped back.
	cutoff := l.now().Add(-back - 24*time.Hour)
	var data []byte
	off := st.Size()
	for off > 0 {
		n := int64(readChunk)
		if off < n {
			n = off
		}
		off -= n
		buf := make([]byte, n, n+int64(len(data)))
		if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
			return nil, err
		}
		data = append(buf, data...)
		if off == 0 {
			break
		}
		// The first line in data may be cut; look at the first whole one.
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			continue
		}
		var r struct {
			Time time.Time `json:"time"`
		}
		rest := data[i+1:]
		if j := bytes.IndexByte(rest, '\n'); j >= 0 && json.Unmarshal(rest[:j], &r) == nil && !r.Time.IsZero() && r.Time.Before(cutoff) {
			data = rest
			break
		}
	}
	return l.withRunning(fold(data))
}

func fold(data []byte) []Entry {
	byID := map[string]*Entry{}
	var order []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var r Entry
		if json.Unmarshal(sc.Bytes(), &r) != nil || r.ID == "" {
			continue
		}
		if r.State == pending {
			r.State = Held // an older ledger's pending entry: a hold placed at its time
			if r.Source != "" && r.Expires == nil {
				exp := r.Time.Add(HoldTTL())
				r.Expires = &exp
			}
		}
		e, ok := byID[r.ID]
		if !ok {
			if r.Source == "" {
				continue // a state record for an entry we never saw
			}
			r.Updated = r.Time
			byID[r.ID] = &r
			order = append(order, r.ID)
			continue
		}
		if r.Source != "" {
			if r.Time.Sub(e.Time) <= LookBack {
				continue // a duplicate id: keep the first
			}
			// An id reused long after (ids are checked only against the recent window): a new entry.
			old := *e
			oldKey := fmt.Sprintf("%s@%d", r.ID, len(order))
			byID[oldKey] = &old
			for k, id := range order {
				if id == r.ID {
					order[k] = oldKey
				}
			}
			r.Updated = r.Time
			byID[r.ID] = &r
			order = append(order, r.ID)
			continue
		}
		e.State, e.Updated = r.State, r.Time
		if r.Exit != nil {
			e.Exit = r.Exit
		}
		if r.Note != "" {
			e.Note = r.Note
		}
		if r.ToolUse != "" || r.Call != "" { // a hook adopting a hold the MCP server placed
			e.ToolUse, e.Session, e.Call = r.ToolUse, r.Session, r.Call
		}
		if r.OverOK {
			e.OverOK = true
		}
	}
	out := make([]Entry, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out
}

// Tx collects records to append while the ledger is locked.
type Tx struct {
	now     time.Time
	records []Entry
	ids     map[string]bool
}

// Add queues a new entry. It fills in the id and time when they're empty, gives a hold its
// expiry, and returns the entry.
func (t *Tx) Add(e Entry) Entry {
	if e.ID == "" || t.ids[e.ID] {
		e.ID = newID(t.ids) // a new entry never reuses an id: that would merge it into another
	}
	t.ids[e.ID] = true
	if e.Time.IsZero() {
		e.Time = t.now
	}
	if e.State == Held && e.Expires == nil {
		exp := e.Time.Add(HoldTTL() + e.HoldFor)
		e.Expires = &exp
	}
	if e.Source == "" {
		e.Source = Wrapper
	}
	t.records = append(t.records, e)
	return e
}

// Now is the time the transaction is stamped with.
func (t *Tx) Now() time.Time { return t.now }

// Set queues a change of state for an existing entry.
func (t *Tx) Set(id string, s State, exit *int, note string) {
	t.records = append(t.records, Entry{ID: id, Time: t.now, State: s, Exit: exit, Note: note})
}

// Adopt ties a hold placed elsewhere (by gcost mcp or gcost estimate) to a Claude Code tool call,
// so the post hook confirms it, or to the wrapper's run.
func (t *Tx) Adopt(id, toolUse, session, call string) {
	t.records = append(t.records, Entry{ID: id, Time: t.now, State: Held, ToolUse: toolUse, Session: session, Call: call, Note: "adopted by the hook"})
}

// Update reads the ledger and lets fn queue records, all under the lock, then appends them in one
// write. Checking a budget and recording the command inside one Update means two agents running
// at once can't both slip under the limit.
func (l *Ledger) Update(fn func(entries []Entry, tx *Tx) error) error {
	if err := os.MkdirAll(filepath.Dir(l.Path), 0o700); err != nil {
		return err
	}
	unlock, err := lock(l.Path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	entries, err := l.Read()
	if err != nil {
		return err
	}
	tx := &Tx{now: l.now(), ids: map[string]bool{}}
	for _, e := range entries {
		tx.ids[e.ID] = true
	}
	if err := fn(entries, tx); err != nil {
		return err
	}
	if len(tx.records) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for _, r := range tx.records {
		js, err := json.Marshal(r)
		if err != nil {
			return err
		}
		buf.Write(js)
		buf.WriteByte('\n')
	}
	if err := appendFile(l.Path, buf.Bytes()); err != nil {
		return err
	}
	// Records about resources left running (and the deletes that end them) also go to a small
	// side file that Read always reads whole: a VM created two months ago must keep counting
	// though Read looks back only LookBack.
	running := map[string]bool{}
	for _, e := range entries {
		if e.Running != nil {
			running[e.ID] = true
		}
	}
	var side bytes.Buffer
	for _, r := range tx.records {
		if r.Running != nil {
			running[r.ID] = true
		}
		if running[r.ID] {
			js, _ := json.Marshal(r)
			side.Write(js)
			side.WriteByte('\n')
		}
	}
	if side.Len() > 0 {
		return appendFile(l.runningPath(), side.Bytes())
	}
	return nil
}

func appendFile(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (l *Ledger) runningPath() string { return strings.TrimSuffix(l.Path, ".jsonl") + "-running.jsonl" }

// withRunning adds the side file's entries that fell out of Read's window.
func (l *Ledger) withRunning(entries []Entry) ([]Entry, error) {
	data, err := os.ReadFile(l.runningPath())
	if errors.Is(err, fs.ErrNotExist) {
		return entries, nil
	}
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, e := range entries {
		have[e.ID] = true
	}
	var old []Entry
	for _, e := range fold(data) {
		if !have[e.ID] {
			old = append(old, e)
		}
	}
	if len(old) == 0 {
		return entries, nil
	}
	return append(old, entries...), nil
}

// Add records one entry and returns it.
func (l *Ledger) Add(e Entry) (Entry, error) {
	var out Entry
	err := l.Update(func(_ []Entry, tx *Tx) error { out = tx.Add(e); return nil })
	return out, err
}

// Finish confirms a hold the caller placed itself (the wrapper, the post hook): ran for exit 0,
// failed otherwise. Unlike Confirm, it doesn't mind an expired hold: the command did run.
func (l *Ledger) Finish(id string, exit int) error {
	return l.Update(func(_ []Entry, tx *Tx) error { tx.Set(id, Outcome(exit), &exit, ""); return nil })
}

// Outcome is ran for exit 0, failed otherwise.
func Outcome(exit int) State {
	if exit != 0 {
		return Failed
	}
	return Ran
}

func (l *Ledger) now() time.Time {
	if l.Now == nil {
		return time.Now()
	}
	return l.Now()
}

// Errors from Confirm and Cancel.
var (
	ErrUnknownHold = errors.New("no hold with that id")
	ErrExpiredHold = errors.New("hold expired")
	ErrConfirmed   = errors.New("already confirmed")
)

func findByID(entries []Entry, id string) (Entry, bool) {
	var e Entry
	ok := false
	for _, x := range entries {
		if x.ID == id {
			e, ok = x, true
		}
	}
	return e, ok
}

// Confirm turns hold id into ran (exit 0 or none) or failed. command, if given, is compared with
// the held command: a mismatch is returned as a warning and still recorded. Confirming a hold a
// second time does nothing (done is false). An expired hold is still confirmed, since the command
// did run, and ErrExpiredHold is returned so the caller can say so.
func (l *Ledger) Confirm(id string, exit *int, command string) (e Entry, done bool, warning string, err error) {
	expired := false
	err = l.Update(func(entries []Entry, tx *Tx) error {
		var ok bool
		if e, ok = findByID(entries, id); !ok {
			return ErrUnknownHold
		}
		if e.State != Held {
			return nil // confirmed or cancelled already: nothing to do
		}
		if held, _, _ := strings.Cut(e.Command, " ["); command != "" && command != e.Command && command != held {
			warning = fmt.Sprintf("the command differs from the held one (held: %s; given: %s); recorded anyway", e.Command, command)
		}
		s := Ran
		if exit != nil {
			s = Outcome(*exit)
		}
		note := warning
		expired = !e.Live(tx.now)
		if expired {
			note = strings.TrimPrefix(note+"; confirmed after the hold expired", "; ")
		}
		tx.Set(id, s, exit, note)
		e.State, done = s, true
		return nil
	})
	if err == nil && done && expired {
		err = ErrExpiredHold
	}
	return e, done, warning, err
}

// Cancel releases a hold. Cancelling a confirmed one is an error; cancelling twice does nothing.
func (l *Ledger) Cancel(id string) (Entry, error) {
	var e Entry
	err := l.Update(func(entries []Entry, tx *Tx) error {
		var ok bool
		e, ok = findByID(entries, id)
		switch {
		case !ok:
			return ErrUnknownHold
		case e.State == Ran || e.State == Failed:
			return ErrConfirmed
		case e.State == Held:
			tx.Set(id, Cancelled, nil, "released")
			e.State = Cancelled
		}
		return nil
	})
	return e, err
}

// PlaceHold checks the budget and places a hold for e in one locked step, so two processes can
// never both take the last cent. Over the budget, and without overOK (the person approved going
// over), it places nothing and returns what's over. e.ID may be preset (an id the person was shown
// when asked); it's replaced if it's taken by then.
func (l *Ledger) PlaceHold(e Entry, limits []Limit, overOK bool) (Entry, []Over, error) {
	var out Entry
	var over []Over
	err := l.Update(func(entries []Entry, tx *Tx) error {
		over = Check(entries, limits, tx.now, e.Session, max(e.Expected, e.Gate))
		if len(over) > 0 && !overOK {
			return nil
		}
		e.State, e.OverOK = Held, overOK && len(over) > 0 || e.OverOK
		out = tx.Add(e)
		return nil
	})
	if out.ID == "" {
		return out, over, err
	}
	return out, nil, err
}

// UnconfirmedCount counts holds that expired unconfirmed in the last 24 hours, in this Claude Code
// session (when there is one) or else from this source. Several mean commands are being denied,
// or run without being confirmed, and gcost can't tell what they cost.
func UnconfirmedCount(entries []Entry, now time.Time, session, source string) int {
	n := 0
	for _, e := range entries {
		if !e.Unconfirmed(now) || e.Time.Before(now.Add(-24*time.Hour)) {
			continue
		}
		if session != "" && e.Session == session || session == "" && e.Source == source {
			n++
		}
	}
	return n
}

// UnconfirmedLimit is how many expired, unconfirmed holds make the hook and the MCP server ask
// the person before placing more.
const UnconfirmedLimit = 3

// RequestTTL is how long a request waits for `gcost approve`.
const RequestTTL = time.Hour

// FindRequest returns the request with this id, if it is still waiting for approval.
func FindRequest(entries []Entry, id string, now time.Time) (Entry, bool) {
	for _, e := range entries {
		if e.ID == id && e.State == Requested && now.Sub(e.Time) < RequestTTL {
			return e, true
		}
	}
	return Entry{}, false
}

// OpenRequests lists requests still waiting for approval, oldest first.
func OpenRequests(entries []Entry, now time.Time) []Entry {
	var out []Entry
	for _, e := range entries {
		if e.State == Requested && now.Sub(e.Time) < RequestTTL {
			out = append(out, e)
		}
	}
	return out
}

// FindAdoptable returns a live hold that gcost mcp or gcost estimate placed for this command and
// that no tool call has adopted yet (the oldest), so the hook or wrapper uses it instead of placing
// a second hold. Without this, "gcost estimate X", then X run under the hook, then "gcost
// confirmed" would count X twice.
//
// A hold priced lower than the command is now (expected or worst more than 1% higher: the folder
// grew since it was priced or approved) doesn't cover it and isn't returned. A hold the person
// approved (OverOK) is preferred.
func FindAdoptable(entries []Entry, command string, expected, worst float64, now time.Time) (Entry, bool) {
	covers := func(held, now float64) bool { return now <= held*1.01+1e-9 }
	var found Entry
	ok := false
	for _, e := range entries {
		if (e.Source == MCP || e.Source == CLI) && e.Live(now) && e.ToolUse == "" && e.Call == "" && e.Command == command &&
			covers(e.Expected, expected) && covers(e.Worst, worst) && (!ok || e.OverOK && !found.OverOK) {
			found, ok = e, true // the oldest, or the oldest the person approved
		}
	}
	return found, ok
}

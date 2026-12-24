// Package ledger keeps a running total of what gcost let run, so many cheap commands can't add up
// to a large bill unseen. It is a local append-only JSON-lines file: each command is one record,
// and each later change of state (ran, failed) is another record with the same id. Nothing is
// ever rewritten. Pure estimates are never recorded.
package ledger

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// State of a recorded command.
type State string

const (
	Pending  State = "pending"  // allowed to run; no word yet on how it ended (counts toward spend)
	Ran      State = "ran"      // ran and exited 0 (counts)
	Failed   State = "failed"   // ran and exited non-zero (counts: it may have written part of its files)
	Declined State = "declined" // a person said no at the prompt (counts for repetition, never for spend)
	Unknown  State = "unknown"  // a stale pending entry the person cleared (no longer counts)
	Approved State = "approved" // the person approved going over the budget for one command (never counts)
	Used     State = "used"     // an approval that a command has used up
)

// Sources.
const (
	Wrapper = "wrapper"
	Hook    = "hook"
	MCP     = "mcp"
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
	Expires  *time.Time `json:"expires,omitempty"` // when an approval lapses

	Updated time.Time `json:"-"` // time of the latest state record
}

// Counts reports whether the entry counts toward spend. A failed command counts too: gcloud may
// have copied 9,000 of 10,000 files before it failed, and those writes are billed.
func (e Entry) Counts() bool { return e.State == Pending || e.State == Ran || e.State == Failed }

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

// NewID returns a random id.
func NewID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Read returns every entry with its latest state, oldest first. A missing file is an empty ledger;
// a line that doesn't parse (a crash mid-write) is skipped.
func (l *Ledger) Read() ([]Entry, error) {
	data, err := os.ReadFile(l.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return fold(data), nil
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
			continue // a duplicate id: keep the first
		}
		e.State, e.Updated = r.State, r.Time
		if r.Exit != nil {
			e.Exit = r.Exit
		}
		if r.Note != "" {
			e.Note = r.Note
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
}

// Add queues a new entry. It fills in the id and time when they're empty, and returns the entry.
func (t *Tx) Add(e Entry) Entry {
	if e.ID == "" {
		e.ID = NewID()
	}
	if e.Time.IsZero() {
		e.Time = t.now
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
	tx := &Tx{now: l.now()}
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
	f, err := os.OpenFile(l.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Add records one entry and returns it.
func (l *Ledger) Add(e Entry) (Entry, error) {
	var out Entry
	err := l.Update(func(_ []Entry, tx *Tx) error { out = tx.Add(e); return nil })
	return out, err
}

// Set records a change of state.
func (l *Ledger) Set(id string, s State, exit *int) error {
	return l.Update(func(_ []Entry, tx *Tx) error { tx.Set(id, s, exit, ""); return nil })
}

// Finish records how a command that ran ended: ran for exit 0, failed otherwise.
func (l *Ledger) Finish(id string, exit int) error {
	s := Ran
	if exit != 0 {
		s = Failed
	}
	return l.Set(id, s, &exit)
}

func (l *Ledger) now() time.Time {
	if l.Now == nil {
		return time.Now()
	}
	return l.Now()
}

// ClearPending marks pending entries older than age as unknown, so they stop counting. It's for
// the person (gcost spend --clear-pending), never the hook. It returns how many it marked.
func (l *Ledger) ClearPending(age time.Duration) (int, error) {
	n := 0
	err := l.Update(func(entries []Entry, tx *Tx) error {
		cut := tx.now.Add(-age)
		for _, e := range entries {
			if e.State == Pending && e.Time.Before(cut) {
				tx.Set(e.ID, Unknown, nil, "pending for over "+age.String()+"; cleared by the person")
				n++
			}
		}
		return nil
	})
	return n, err
}

// ApprovalTTL is how long an approval lasts: GCOST_APPROVAL_TTL (a duration such as 30m), default 1 hour.
func ApprovalTTL() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("GCOST_APPROVAL_TTL")); err == nil && d > 0 {
		return d
	}
	return time.Hour
}

// FindApproval returns an approval the person gave (through the MCP server) that covers command
// at this cost: not used, not expired, for this command (or for any one command, when it was given
// for a planned amount), and at least this cost. Each approval covers one command, once.
func FindApproval(entries []Entry, command string, cost float64, now time.Time) (Entry, bool) {
	var best Entry
	found := false
	for _, e := range entries {
		if e.State != Approved || e.Expires == nil || !now.Before(*e.Expires) {
			continue
		}
		if e.Command != "" && e.Command != command {
			continue
		}
		limit := e.Worst
		if limit < e.Expected {
			limit = e.Expected
		}
		if cost > limit+1e-9 {
			continue
		}
		if !found || e.Expires.Before(*best.Expires) {
			best, found = e, true
		}
	}
	return best, found
}

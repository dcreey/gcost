package parse

import (
	"strconv"
	"strings"
)

// Found is a gcloud, gsutil or bq command found in a shell line.
type Found struct {
	Words []string // the command, from gcloud or gsutil on
	Tool  string   // "gcloud", "gsutil" or "bq"
	Loop  string   // "" outside a loop, else for, while, until, xargs, parallel or "find -exec"
	Runs  int      // how many times it runs: 1 outside loops, the length of a literal list, 0 when unknown
	Item  string   // the first item of a literal for-list, and the loop variable, to estimate one run
	Var   string
	// Dir is where an earlier `cd` in the same line left the shell, as written ("" if none):
	// absolute, relative to the line's starting directory, or starting with ~. DirUnknown is set
	// instead, to the cd as written, when gcost can't tell (cd $D, cd -, a cd in a loop,
	// condition or pipeline): then relative local paths can't be found.
	Dir        string
	DirUnknown string
}

// where is the scan's idea of the shell's directory.
type where struct{ dir, unknown string }

// cd follows one cd (or pushd/popd) command.
func (w where) cd(args []string, uncertain bool) where {
	cmd := args[0]
	args = args[1:]
	for len(args) > 0 && (args[0] == "-L" || args[0] == "-P" || args[0] == "-e" || args[0] == "-@" || args[0] == "--") {
		args = args[1:]
	}
	written := strings.Join(append([]string{cmd}, args...), " ")
	if uncertain || cmd == "popd" {
		return where{unknown: written}
	}
	target := "~"
	if len(args) > 0 {
		target = args[0]
	}
	switch {
	case target == "-" || strings.ContainsAny(target, "$`*?["):
		return where{unknown: written}
	case strings.HasPrefix(target, "/") || target == "~" || strings.HasPrefix(target, "~/"):
		return where{dir: target}
	case w.unknown != "":
		return w // relative to a directory gcost doesn't know
	case w.dir == "":
		return where{dir: target}
	}
	return where{dir: strings.TrimSuffix(w.dir, "/") + "/" + target}
}

// Scan finds gcloud, gsutil and bq commands in a shell line, including those inside for/while/until
// loops, xargs, parallel and find -exec, and gsutil commands inside such loops. It's a heuristic
// for what an agent runs, not a shell parser.
func Scan(line string) []Found {
	var out []Found
	var stack []frame
	var next *frame // a loop header seen, waiting for its `do`
	var at where
	var saved []where // directories to return to when a subshell or command substitution ends
	ifs := 0          // open if blocks
	prevEnd := ""
	segs := Segments(line)
	for _, seg := range segs {
		w, end := seg.Words, seg.End
		at, saved = subshell(prevEnd, at, saved) // entering or leaving ( ... ) after the last segment
		prev := prevEnd
		prevEnd = end
		for len(w) > 0 {
			switch w[0] {
			case "do":
				if next != nil {
					stack = append(stack, *next)
					next = nil
				} else {
					stack = append(stack, frame{kind: "loop"})
				}
				w = w[1:]
				continue
			case "done":
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
				w = nil
				continue
			case "if":
				ifs++
				w = w[1:]
				continue
			case "fi":
				ifs = max(ifs-1, 0)
				w = w[1:]
				continue
			case "then", "else", "elif", "{", "}", "!":
				w = w[1:]
				continue
			}
			break
		}
		w = stripPrefixes(w)
		if len(w) == 0 {
			continue
		}
		if w[0] == "cd" || w[0] == "pushd" || w[0] == "popd" {
			// A cd in a loop, an if, after || or in a pipeline may or may not happen.
			uncertain := len(stack) > 0 || next != nil || ifs > 0 || prev == "||" || prev == "|" || end == "|" || end == "|&" || end == "&"
			at = at.cd(w, uncertain)
			continue
		}
		switch w[0] {
		case "for":
			f := forHeader(w)
			next = &f
			continue
		case "while", "until":
			next = &frame{kind: w[0]}
			continue
		}
		loop, runs, item, v := "", 1, "", ""
		for _, f := range stack {
			loop, item, v = f.kind, f.item, f.name
			runs *= f.runs
		}
		cmd, tool, inner, innerRuns := command(w)
		if cmd == nil {
			continue
		}
		if inner != "" {
			loop = inner
			runs *= innerRuns
		}
		if tool == "gsutil" && loop == "" {
			continue // gsutil isn't estimated; only its loops are flagged
		}
		out = append(out, Found{Words: cmd, Tool: tool, Loop: loop, Runs: runs, Item: item, Var: v, Dir: at.dir, DirUnknown: at.unknown})
	}
	return out
}

// subshell keeps a cd inside ( ... ) or $( ... ) from leaking out: a segment ending in "("
// saves the directory for after the matching ")", which restores it.
func subshell(end string, at where, saved []where) (where, []where) {
	switch end {
	case "(":
		saved = append(saved, at)
	case ")":
		if n := len(saved); n > 0 {
			at, saved = saved[n-1], saved[:n-1]
		}
	}
	return at, saved
}

// frame is a loop the scan is inside.
type frame struct {
	kind string
	runs int    // 0: unknown
	item string // first item of a literal list
	name string // the loop variable
}

// stripPrefixes drops leading VAR=value assignments and sudo, env, time, command, exec, nohup.
func stripPrefixes(w []string) []string {
	for len(w) > 0 && (strings.Contains(w[0], "=") && !strings.HasPrefix(w[0], "-") ||
		w[0] == "sudo" || w[0] == "env" || w[0] == "time" || w[0] == "command" || w[0] == "exec" || w[0] == "nohup") {
		w = w[1:]
	}
	return w
}

// forHeader reads `for VAR in a b c`. The count is known only for a literal list: no $, backtick,
// glob or command substitution. {1..20} counts.
func forHeader(w []string) frame {
	f := frame{kind: "for"}
	if len(w) < 3 || w[2] != "in" {
		return f // for ((...)) or `for x` over "$@": unknown
	}
	f.name = w[1]
	n := 0
	for _, x := range w[3:] {
		if strings.ContainsAny(x, "$`*?[") {
			return f
		}
		if c, first, ok := braceRange(x); ok {
			n += c
			if f.item == "" {
				f.item = first
			}
			continue
		}
		if strings.ContainsAny(x, "{}") {
			return f
		}
		if f.item == "" {
			f.item = x
		}
		n++
	}
	f.runs = n
	return f
}

// braceRange reads {1..20}.
func braceRange(x string) (int, string, bool) {
	if !strings.HasPrefix(x, "{") || !strings.HasSuffix(x, "}") {
		return 0, "", false
	}
	a, b, ok := strings.Cut(x[1:len(x)-1], "..")
	if !ok {
		return 0, "", false
	}
	i, err1 := strconv.Atoi(a)
	j, err2 := strconv.Atoi(b)
	if err1 != nil || err2 != nil {
		return 0, "", false
	}
	if j < i {
		i, j = j, i
	}
	return j - i + 1, a, true
}

// command finds a cloud command in one simple command: gcloud/gsutil itself, or behind xargs,
// parallel or find -exec. It returns the command words, the tool, the wrapping loop kind (if any)
// and how many runs that wrapper makes (0 unknown).
func command(w []string) ([]string, string, string, int) {
	tool := func(x string) string {
		switch {
		case x == "gcloud" || strings.HasSuffix(x, "/gcloud"):
			return "gcloud"
		case x == "gsutil" || strings.HasSuffix(x, "/gsutil"):
			return "gsutil"
		case x == "bq" || strings.HasSuffix(x, "/bq"):
			return "bq"
		}
		return ""
	}
	at := func(start int) int {
		for i := start; i < len(w); i++ {
			if tool(w[i]) != "" {
				return i
			}
		}
		return -1
	}
	keep := func(cmd []string) ([]string, string) {
		return cmd, tool(cmd[0]) // every gcloud command: storage, or priced as a resource
	}
	switch {
	case tool(w[0]) != "":
		c, t := keep(w)
		return c, t, "", 1
	case w[0] == "xargs":
		if i := at(1); i > 0 {
			c, t := keep(w[i:])
			return c, t, "xargs", 0
		}
	case w[0] == "parallel":
		if i := at(1); i > 0 {
			cmd, runs := w[i:], 0
			for j, x := range cmd {
				if x == ":::" {
					runs = len(cmd) - j - 1
					for _, a := range cmd[j+1:] {
						if strings.ContainsAny(a, "$`*?[") {
							runs = 0
						}
					}
					cmd = cmd[:j]
					break
				}
			}
			c, t := keep(cmd)
			return c, t, "parallel", runs
		}
	case w[0] == "find":
		for j, x := range w {
			if (x == "-exec" || x == "-execdir" || x == "-ok" || x == "-okdir") && j+1 < len(w) && tool(w[j+1]) != "" {
				cmd := w[j+1:]
				for k, y := range cmd {
					if y == ";" || y == "+" {
						cmd = cmd[:k]
						break
					}
				}
				c, t := keep(cmd)
				return c, t, "find -exec", 0
			}
		}
	}
	return nil, "", "", 0
}

// isStorage reports whether gcloud words name the storage group.
func isStorage(w []string) bool { return len(w) > 1 && HasStorageWord(w[1:]) }

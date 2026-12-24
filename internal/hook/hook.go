// Package hook is a Claude Code PreToolUse hook: it estimates every `gcloud storage` command in a
// Bash tool call and asks the person first when the estimate is above the limit (GCOST_MAX,
// default $1, lab rule 27), when gcost can't estimate it, or when confidence is low with a big gap.
// Under the limit it stays silent and the command runs as usual. It never allows a command on its own.
package hook

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/dcreey/gcost/internal/app"
	"github.com/dcreey/gcost/internal/estimate"
	"github.com/dcreey/gcost/internal/facts"
	"github.com/dcreey/gcost/internal/parse"
)

// Source lets tests replace the live lookups.
var Source facts.Source

type input struct {
	ToolName  string `json:"tool_name"`
	ToolInput struct {
		Command string `json:"command"`
	} `json:"tool_input"`
}

// Run reads the hook input and writes a decision. It always exits 0: a broken hook must not block work.
func Run(stdin io.Reader, stdout, stderr io.Writer) int {
	var in input
	if err := json.NewDecoder(stdin).Decode(&in); err != nil || in.ToolName != "Bash" {
		return 0
	}
	cmds := parse.FindStorageCommands(in.ToolInput.Command)
	if len(cmds) == 0 {
		return 0
	}
	limit := 1.0
	if v := os.Getenv("GCOST_MAX"); v != "" {
		if n, err := strconv.ParseFloat(strings.TrimPrefix(v, "$"), 64); err == nil {
			limit = n
		}
	}
	var reasons []string
	ask := false
	for _, words := range cmds {
		b, _, err := app.Estimate(words, app.DefaultFlags(), Source)
		if err != nil {
			reasons = append(reasons, fmt.Sprintf("%s: gcost couldn't read it (%v)", strings.Join(words, " "), err))
			ask = true
			continue
		}
		switch {
		case b.Kind == "not-estimated":
			ask = true
			reasons = append(reasons, b.Text())
		case b.Kind == "estimated" && (b.Limit() > limit || b.Confidence == estimate.Low && b.BigGap):
			ask = true
			reasons = append(reasons, b.Text())
		}
	}
	if !ask {
		return 0
	}
	out := map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName":            "PreToolUse",
		"permissionDecision":       "ask",
		"permissionDecisionReason": fmt.Sprintf("gcost: this may cost more than %s, or it can't be estimated.\n\n%s", estimate.Money(limit), strings.Join(reasons, "\n")),
	}}
	_ = json.NewEncoder(stdout).Encode(out)
	return 0
}

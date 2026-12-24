// Package hook speaks the format of Claude Code's PreToolUse hooks:
// https://code.claude.com/docs/en/hooks#pretooluse
package hook

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/hellosyed/kubebrake/internal/config"
	"github.com/hellosyed/kubebrake/internal/guard"
)

// input is the part of the hook's input that matters here.
type input struct {
	ToolName  string `json:"tool_name"`
	Cwd       string `json:"cwd"`
	ToolInput struct {
		Command string `json:"command"`
	} `json:"tool_input"`
}

type output struct {
	Specific specific `json:"hookSpecificOutput"`
}

type specific struct {
	Event    string `json:"hookEventName"`
	Decision string `json:"permissionDecision"`
	Reason   string `json:"permissionDecisionReason"`
}

const maxInput = 32 << 20

// Run reads one hook call and answers it. It writes nothing if it has no
// objection, so that Claude Code's own permission rules decide. An "allow"
// would skip them.
func Run(in io.Reader, out io.Writer, env map[string]string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = answer(out, config.Ask, fmt.Sprintf("it failed to check the command, which is a bug: %v", r))
		}
	}()
	data, err := io.ReadAll(io.LimitReader(in, maxInput))
	if err != nil {
		return answer(out, config.Ask, "it can't read the hook's input: "+err.Error())
	}
	var call input
	if err := json.Unmarshal(data, &call); err != nil {
		return answer(out, config.Ask, "it can't read the hook's input: "+err.Error())
	}
	command := call.ToolInput.Command
	switch call.ToolName {
	case "Bash", "Monitor":
	case "PowerShell":
		if !simple.MatchString(command) {
			if tools.MatchString(command) {
				return answer(out, config.Ask, "the command mentions kubectl or helm, and it can't read PowerShell.")
			}
			return nil
		}
	default:
		return nil
	}
	if strings.TrimSpace(command) == "" {
		return nil
	}
	cfg, cfgErr := config.Load(config.Path(env))
	r := guard.Check(command, guard.Options{Config: cfg, ConfigError: cfgErr, Env: env, Dir: call.Cwd})
	return answer(out, r.Decision, strings.Join(r.Reasons, " "))
}

var (
	// simple matches commands that mean the same in PowerShell and in Bash.
	simple = regexp.MustCompile(`^[\w ./:=,-]+$`)
	tools  = regexp.MustCompile(`(?i)\b(kubectl|helm|k)\b`)
)

func answer(out io.Writer, d config.Decision, reason string) error {
	if d == config.Allow {
		return nil
	}
	text := "kubebrake: " + reason
	if d == config.Deny {
		// Claude reads this.
		text += " This was blocked on purpose. Don't look for another way to run it. Tell the user what you wanted to do and why, " +
			"and let them run it themselves."
	}
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	return enc.Encode(output{Specific: specific{Event: "PreToolUse", Decision: d.String(), Reason: text}})
}

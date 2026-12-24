package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const kubeconfig = `
current-context: prod-eu
contexts:
  - {name: prod-eu, context: {cluster: prod-eu}}
  - {name: kind-dev, context: {cluster: kind-dev}}
`

// program builds kubebrake once and gives it a home folder of its own.
type program struct {
	path, home string
}

func build(t *testing.T) program {
	t.Helper()
	p := program{path: filepath.Join(t.TempDir(), "kubebrake"), home: t.TempDir()}
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", p.path, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	p.write(t, ".kube/config", kubeconfig)
	return p
}

func (p program) write(t *testing.T, name, text string) {
	t.Helper()
	file := filepath.Join(p.home, name)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (p program) run(t *testing.T, stdin string, args ...string) (stdout string, code int) {
	t.Helper()
	return execute(t, p.home, stdin, p.path, args...)
}

func execute(t *testing.T, home, stdin, path string, args ...string) (stdout string, code int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), path, args...)
	cmd.Env = []string{"HOME=" + home}
	cmd.Dir = home
	cmd.Stdin = strings.NewReader(stdin)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return out.String() + errOut.String(), exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), 0
}

// call returns hook input as the docs of Claude Code show it.
func call(t *testing.T, home, event, tool string, input map[string]any) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"session_id": "abc123", "transcript_path": home + "/.claude/projects/x/abc123.jsonl", "cwd": home,
		"permission_mode": "default", "hook_event_name": event, "tool_name": tool, "tool_input": input, "tool_use_id": "toolu_01",
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

type answer struct {
	Specific struct {
		Event    string `json:"hookEventName"`
		Decision string `json:"permissionDecision"`
		Reason   string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

func TestHook(t *testing.T) {
	p := build(t)
	bash := func(command string) string {
		return call(t, p.home, "PreToolUse", "Bash", map[string]any{"command": command, "description": "x", "timeout": 1000})
	}
	for name, tt := range map[string]struct{ input, want, reason string }{
		"read":              {bash("kubectl get pods"), "", ""},
		"unrelated":         {bash("ls && echo hi"), "", ""},
		"write":             {bash("kubectl apply -f x.yaml"), "ask", `context "prod-eu"`},
		"destroy":           {bash("cd app && kubectl delete ns web"), "deny", "let them run it themselves"},
		"other context":     {bash("kubectl --context kind-dev delete ns web"), "", ""},
		"monitor":           {call(t, p.home, "PreToolUse", "Monitor", map[string]any{"command": "kubectl delete ns web"}), "deny", ""},
		"monitor websocket": {call(t, p.home, "PreToolUse", "Monitor", map[string]any{"ws": map[string]any{"url": "wss://x"}}), "", ""},
		"skill command":     {call(t, p.home, "PreSkillShellCommand", "Bash", map[string]any{"command": "kubectl delete ns web"}), "deny", ""},
		"other tool":        {call(t, p.home, "PreToolUse", "Write", map[string]any{"file_path": "/x", "content": "kubectl delete ns web"}), "", ""},
		"powershell":        {call(t, p.home, "PreToolUse", "PowerShell", map[string]any{"command": "kubectl delete ns web"}), "deny", ""},
		"powershell syntax": {call(t, p.home, "PreToolUse", "PowerShell", map[string]any{"command": "$x | % { kubectl delete $_ }"}), "ask", "PowerShell"},
		"powershell other":  {call(t, p.home, "PreToolUse", "PowerShell", map[string]any{"command": "Get-ChildItem | Sort-Object"}), "", ""},
		"not JSON":          {"{", "ask", "can't read the hook's input"},
		"empty":             {"", "ask", "can't read the hook's input"},
		"wrong type":        {`{"tool_name":"Bash","tool_input":{"command":1}}`, "ask", "can't read the hook's input"},
	} {
		t.Run(name, func(t *testing.T) {
			out, code := p.run(t, tt.input, "hook")
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, out)
			}
			if tt.want == "" {
				if out != "" {
					t.Fatalf("got %s, want no output", out)
				}
				return
			}
			var a answer
			if err := json.Unmarshal([]byte(out), &a); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if a.Specific.Event != "PreToolUse" || a.Specific.Decision != tt.want || !strings.Contains(a.Specific.Reason, tt.reason) {
				t.Errorf("got %s", out)
			}
		})
	}
}

// TestInstalledHook installs the hook in a temporary home folder, runs it the
// way the settings file says, and removes it again.
func TestInstalledHook(t *testing.T) {
	p := build(t)
	p.write(t, ".config/kubebrake/config.yaml", `production: ["kind-*"]`)
	if out, code := p.run(t, "", "install"); code != 0 || !strings.Contains(out, "Added the hook") {
		t.Fatalf("%d: %s", code, out)
	}
	file := filepath.Join(p.home, ".claude", "settings.json")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string
				Args    []string
			}
		}
	}
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	h := s.Hooks["PreToolUse"][0].Hooks[0]
	in := call(t, p.home, "PreToolUse", "Bash", map[string]any{"command": "kubectl --context kind-dev delete ns web"})
	if out, code := execute(t, p.home, in, h.Command, h.Args...); code != 0 || !strings.Contains(out, `"deny"`) {
		t.Errorf("%d: %s", code, out)
	}
	if out, code := p.run(t, "", "uninstall"); code != 0 || !strings.Contains(out, "Removed the hook") {
		t.Errorf("%d: %s", code, out)
	}
	if data, _ := os.ReadFile(file); string(data) != "{}\n" {
		t.Errorf("left %s", data)
	}
}

func TestCheck(t *testing.T) {
	p := build(t)
	for command, want := range map[string]int{"kubectl get pods": 0, "kubectl apply -f x": 10, "kubectl delete ns web": 20} {
		if out, code := p.run(t, "", "check", command); code != want {
			t.Errorf("%s: got %d, want %d: %s", command, code, want, out)
		}
	}
	if _, code := p.run(t, "", "nonsense"); code != 1 {
		t.Errorf("got %d for a wrong command", code)
	}
	if out, code := p.run(t, "", "version"); code != 0 || !strings.HasPrefix(out, "kubebrake ") {
		t.Errorf("%d: %s", code, out)
	}
}

package guard

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"mvdan.cc/sh/v3/syntax"

	"github.com/hellosyed/kubebrake/internal/config"
)

// fakeTool stands in for kubectl and helm. It writes down how it was called, in
// a file for each process, and keeps the current context in another file.
// With FAKE_FAILS, every call fails.
const fakeTool = `#!/bin/sh
{
	printf '%s\036%s\036%s\036%s' "${0##*/}" "${KUBECONFIG-}" "${HELM_KUBECONTEXT-}" "$(cat "$FAKE_HOME/current")"
	for a in "$@"; do printf '\036%s' "$a"; done
} > "$FAKE_HOME/calls/$$"
[ -z "$FAKE_FAILS" ] || exit 1
case "$1 $2" in
"config use-context"|"config use")
	case "$3" in
	prod-eu|billing|edge|shared|nonprod|kind-dev) printf %s "$3" > "$FAKE_HOME/current" ;;
	*) exit 1 ;;
	esac ;;
"config current-context") cat "$FAKE_HOME/current" ;;
"get pods") echo pod/api ;;
esac
`

// skipInShell matches rows that can't run here: they could reach programs
// outside of the fake PATH, or they never end.
var skipInShell = regexp.MustCompile(`/usr/|/opt/|/bin/|bash -l|command -p|while true|until|while kubectl|^watch|coproc|^\$EDITOR|/tmp/`)

func TestAgainstBash(t *testing.T) { compare(t, "bash", "--noprofile", "--norc", "-c") }

// Claude Code runs commands in the user's own shell, which is often zsh.
func TestAgainstZsh(t *testing.T) { compare(t, "zsh", "-f", "-c") }

// compare runs the table in a real shell, with a fake kubectl and helm
// and almost nothing else on the PATH. Each call that the shell makes is then checked
// on its own. The decision for the whole line must be at least as strict, or ask
// because the program or the subcommand wasn't known.
func compare(t *testing.T, name string, flags ...string) {
	shell, err := exec.LookPath(name)
	if err != nil {
		t.Skip("there is no " + name)
	}
	bin := t.TempDir()
	for _, name := range []string{"kubectl", "helm", "k", "kubecolor", "kubectl1.31", "kubectl-argo"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(fakeTool), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"bash", "zsh", "sh", "env", "xargs", "cat", "nice", "nohup", "find", "base64", "head", "grep", "timeout", "stdbuf"} {
		real, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		if err := os.Symlink(real, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	calls := make(chan int, 2000)
	t.Run("rows", func(t *testing.T) {
		for _, r := range table(t) {
			if skipInShell.MatchString(r.command) || r.context == "none" {
				continue
			}
			for _, fails := range []string{"", "yes"} {
				t.Run("", func(t *testing.T) {
					t.Parallel()
					dir := home(t)
					use(t, dir, r.context)
					if err := os.WriteFile(filepath.Join(dir, "current"), []byte(r.context), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(filepath.Join(dir, "calls"), 0o700); err != nil {
						t.Fatal(err)
					}
					line := Check(r.command, options(dir))

					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					cmd := exec.CommandContext(ctx, shell, append(slices.Clone(flags), r.command)...)
					cmd.Dir = dir
					cmd.Env = []string{"HOME=" + dir, "PATH=" + bin, "FAKE_HOME=" + dir, "FAKE_FAILS=" + fails}
					// Background jobs can outlive the shell. They hold the output open, so
					// Run waits for them too.
					var out bytes.Buffer
					cmd.Stdout, cmd.Stderr = &out, &out
					cmd.WaitDelay = 5 * time.Second
					_ = cmd.Run() // many rows fail on purpose
					if ctx.Err() != nil {
						t.Fatalf("line %d: %s: took too long", r.line, r.command)
					}

					files, err := os.ReadDir(filepath.Join(dir, "calls"))
					if err != nil {
						t.Fatal(err)
					}
					n := 0
					for _, file := range files {
						data, err := os.ReadFile(filepath.Join(dir, "calls", file.Name()))
						if err != nil {
							t.Fatal(err)
						}
						f := strings.Split(string(data), "\x1e")
						if len(f) < 4 {
							t.Fatalf("line %d: the fake wrote %q", r.line, data)
						}
						n++
						var words []string
						for _, word := range append([]string{f[0]}, f[4:]...) {
							q, err := syntax.Quote(word, syntax.LangBash)
							if err != nil {
								t.Fatal(err)
							}
							words = append(words, q)
						}
						opts := options(dir)
						if f[1] != "" {
							opts.Env["KUBECONFIG"] = f[1]
						}
						if f[2] != "" {
							opts.Env["HELM_KUBECONTEXT"] = f[2]
						}
						use(t, dir, f[3])
						one := Check(strings.Join(words, " "), opts)
						asked := line.Decision == config.Ask && slices.ContainsFunc(line.Reasons, func(s string) bool {
							return strings.Contains(s, "is only known when")
						})
						if one.Decision > line.Decision && !asked {
							t.Errorf("line %d: %s\n\tgot %s, but it ran %q, which gets %s", r.line, r.command, line.Decision, words, one.Decision)
						}
					}
					calls <- n
				})
			}
		}
	})
	close(calls)
	total := 0
	for n := range calls {
		total += n
	}
	t.Logf("%s made %d calls", name, total)
	if total < 200 {
		t.Errorf("%s made only %d calls, so this test doesn't test much", name, total)
	}
}

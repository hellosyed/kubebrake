// Command kubebrake is a safety hook for Claude Code. It blocks destructive
// kubectl and helm commands that go to production, and asks before risky ones.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"

	"github.com/hellosyed/kubebrake/internal/config"
	"github.com/hellosyed/kubebrake/internal/guard"
	"github.com/hellosyed/kubebrake/internal/hook"
	"github.com/hellosyed/kubebrake/internal/settings"
)

const usage = `kubebrake blocks destructive kubectl and helm commands that go to production.

Usage:
  kubebrake install   [-settings FILE]   add the hook to Claude Code
  kubebrake uninstall [-settings FILE]   remove the hook
  kubebrake check 'COMMAND'              show the decision for a command, without running it
  kubebrake hook                         answer a hook call on standard input
  kubebrake version

check exits with 0 for allow, 10 for ask and 20 for deny.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, environment()))
}

func environment() map[string]string {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if name, value, ok := strings.Cut(kv, "="); ok {
			env[name] = value
		}
	}
	return env
}

func run(args []string, in io.Reader, out, errOut io.Writer, env map[string]string) int {
	command := ""
	if len(args) > 0 {
		command, args = args[0], args[1:]
	}
	fail := func(err error) int {
		fmt.Fprintln(errOut, "kubebrake:", err)
		return 1
	}
	switch command {
	case "hook":
		if err := hook.Run(in, out, env); err != nil {
			return fail(err)
		}
	case "check":
		if len(args) == 0 {
			fmt.Fprint(errOut, usage)
			return 1
		}
		return check(strings.Join(args, " "), out, env)
	case "install", "uninstall":
		flags := flag.NewFlagSet(command, flag.ContinueOnError)
		flags.SetOutput(errOut)
		file := flags.String("settings", settings.Path(env), "the settings file to change")
		if err := flags.Parse(args); err != nil {
			return 1
		}
		if err := change(command, *file, out, env); err != nil {
			return fail(err)
		}
	case "version", "-version", "--version":
		fmt.Fprintln(out, "kubebrake", version())
	case "help", "-h", "-help", "--help":
		fmt.Fprint(out, usage)
	default:
		fmt.Fprint(errOut, usage)
		return 1
	}
	return 0
}

func change(command, file string, out io.Writer, env map[string]string) error {
	if command == "uninstall" {
		changed, err := settings.Uninstall(file)
		if err != nil {
			return err
		}
		if changed {
			fmt.Fprintf(out, "Removed the hook from %s. You can delete the program now.\n", file)
		} else {
			fmt.Fprintf(out, "The hook isn't in %s.\n", file)
		}
		return nil
	}
	program, err := os.Executable()
	if err != nil {
		return err
	}
	if strings.Contains(program, string(filepath.Separator)+"go-build") {
		return fmt.Errorf("%s is a temporary build. Install the program first, with go install", program)
	}
	changed, err := settings.Install(file, program)
	if err != nil {
		return err
	}
	if changed {
		fmt.Fprintf(out, "Added the hook to %s. It runs %s, so remove the hook before you move or delete that file.\n", file, program)
	} else {
		fmt.Fprintf(out, "The hook is already in %s.\n", file)
	}
	path := config.Path(env)
	switch _, err := config.Load(path); {
	case err != nil:
		fmt.Fprintf(out, "The config file can't be used, so every change to a cluster will ask: %v\n", err)
	default:
		fmt.Fprintf(out, "Production clusters are set in %s. Without that file, the defaults apply.\n", path)
	}
	return nil
}

func check(command string, out io.Writer, env map[string]string) int {
	dir, _ := os.Getwd()
	cfg, err := config.Load(config.Path(env))
	r := guard.Check(command, guard.Options{Config: cfg, ConfigError: err, Env: env, Dir: dir})
	fmt.Fprintln(out, r.Decision)
	for _, f := range r.Seen {
		fmt.Fprintf(out, "  %-5s %s (%s) on %s (%s)\n", f.Decision, f.Command, f.Kind, f.Target, f.Group)
	}
	for _, reason := range r.Reasons {
		fmt.Fprintf(out, "  %s\n", reason)
	}
	switch r.Decision {
	case config.Ask:
		return 10
	case config.Deny:
		return 20
	case config.Allow:
	}
	return 0
}

func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "(unknown)"
}

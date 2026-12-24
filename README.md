# kubebrake

A safety hook for [Claude Code](https://code.claude.com/docs) that blocks destructive `kubectl` and `helm` commands on production clusters, and asks before other risky ones.

```console
$ kubebrake check 'kubectl config use-context prod-eu && kubectl get pods -o name | xargs kubectl delete'
deny
  allow kubectl config use-context (read) on context "kind-dev" (safe)
  allow kubectl get (read) on context "prod-eu" (production)
  deny  kubectl delete (destroy) on context "prod-eu" (production)
  kubectl delete goes to production, context "prod-eu".
```

> [!IMPORTANT]
> This catches mistakes. It is not a security boundary. It reads a command before it runs, and there are [ways around it](#known-bypasses). The real control is RBAC: [give Claude credentials that can't delete anything in production](#use-rbac-too).

## Quick start

You need [Go](https://go.dev/dl/) 1.26 or later, and Claude Code 2.1.295 or later. Older versions of Claude Code don't know `onFailure`, the setting that stops a command if the hook itself fails.

```bash
git clone https://github.com/hellosyed/kubebrake
cd kubebrake
go install .
"$(go env GOPATH)/bin/kubebrake" install
```

`install` adds one entry to `~/.claude/settings.json` and leaves the rest of the file as it is. Use `-settings .claude/settings.json` for a single project. Type `/hooks` in Claude Code to see the entry.

Then tell it [which clusters are production](#configuration), and try it without running anything. If your shell doesn't find `kubebrake`, add `$(go env GOPATH)/bin` to your `PATH`.

```bash
kubebrake check 'kubectl --context my-cluster delete ns web'
```

To remove it, run `uninstall` **before** you delete the program. Otherwise Claude Code can't find the hook and blocks every shell command.

```bash
kubebrake uninstall
rm "$(go env GOPATH)/bin/kubebrake"
```

Your config file stays. Delete `~/.config/kubebrake` too if you don't need it.

## What it decides

| | Production | Other | Safe | Unknown cluster |
| --- | --- | --- | --- | --- |
| **Read**: `get`, `logs`, `diff`, `--dry-run`, `helm list` | allow | allow | allow | allow |
| **Write**: `apply`, `scale`, `exec`, `rollout restart`, `helm upgrade` | ask | ask | allow | ask |
| **Destroy**: `delete`, `drain`, `helm uninstall` | **deny** | ask | allow | ask |
| **Unknown**: a plugin, or a subcommand from a variable | ask | ask | ask | ask |

- **Allow** means that kubebrake stays silent. Claude Code's own permission rules still apply, so you may be asked anyway.
- **Ask** shows you the reason in the permission prompt. In a `claude -p` run, where nobody can answer, Claude Code denies the command.
- **Deny** gives Claude the reason, and tells it to leave the command to you.

Some flags make a write destructive: `--force` on `apply`, `replace` and `helm upgrade`, `--prune`, `--replicas=0`, and a `NoExecute` taint.

If a line has several commands, the strictest decision counts.

## Configuration

The file is `~/.config/kubebrake/config.yaml`. It is read on every call, so changes apply at once. Everything is optional, and these are the defaults:

```yaml
# Patterns for the name of the context, the name of the cluster, or the address
# of the server. Upper and lower case are the same. The last pattern that
# matches decides, and "!" takes a name out again.
production: ["*prod*", "*prd*", "!*nonprod*", "!*non-prod*", "!*preprod*", "!*pre-prod*"]

# Clusters where anything goes. Production wins if a cluster is in both lists.
safe: ["kind-*", "k3d-*", "minikube", "docker-desktop", "rancher-desktop", "colima", "orbstack"]

policy:
  production: {read: allow, write: ask, destroy: deny}
  other: {read: allow, write: ask, destroy: ask}
  safe: {read: allow, write: allow, destroy: allow}
```

A list replaces the default list, so repeat the entries you want to keep. These two maps add to the defaults:

```yaml
# Shell aliases. Built in: k, kubecolor, and those of Oh My Zsh's kubectl plugin
# that can change something.
aliases:
  kp: kubectl --context live-eu
  oc: kubectl

# What plugins do: read, write or destroy.
commands:
  kubectl cnpg status: read
  kubectl argo rollouts abort: write
```

If the file has a mistake, only reads get through without a question. There is no config file per project.

## How it works out the cluster

It reads kubeconfig files itself, and never runs `kubectl` or contacts a cluster. It looks at `--context`, `--cluster`, `--server`, `--kubeconfig`, `KUBECONFIG` with several files, `HELM_KUBECONTEXT`, `HELM_KUBEAPISERVER` and the current context. It leaves out the users in a kubeconfig, and with them the credentials.

It also follows changes within a command line:

| Command | Decision with `kind-dev` as the current context |
| --- | --- |
| `kubectl config use-context prod-eu; kubectl delete ns web` | deny |
| `export KUBECONFIG=~/prod.yaml; kubectl delete ns web` | deny |
| `for c in kind-dev prod-eu; do kubectl --context $c delete ns web; done` | deny |
| `aws eks update-kubeconfig --name main; kubectl delete ns web` | ask |
| `kubectl --context "$CTX" delete ns web` | ask |

A switch can fail, and after a `;` the next command runs anyway. So from production, `kubectl config use-context kind-dev; kubectl delete ns web` is denied. With `&&` or `--context kind-dev` it is allowed.

## What it sees through

A real shell parser, [mvdan.cc/sh](https://github.com/mvdan/sh), reads the command. So it finds `kubectl` in:

- compound commands, pipes, subshells, loops, functions, `$(...)` and here-documents
- `sh -c`, `eval`, `echo ... | sh`, `xargs`, `find -exec`, and scripts that the same command writes and runs
- `env`, `sudo`, `timeout`, `nohup`, `watch`, and wrappers it doesn't know, such as `aws-vault exec x -- kubectl`
- full paths, `k`, `kube""ctl`, `$'\x6b...'`, `{kubectl,delete}` and variables with a known value

Text is left alone: `echo "kubectl delete"`, `grep -r "kubectl delete" .` and commit messages are fine.

It asks if it can't tell, for example with `curl ... | sh`, `kubectl $VERB`, or Python code that mentions `kubectl`. On a safe cluster, `kubectl delete pod $POD` asks too, because an unquoted variable can contain more flags. `"$POD"` in quotes doesn't.

The [decisions table](internal/guard/testdata/decisions.txt) lists about 500 commands with the decision for each.

## Known bypasses

These get past it, and Claude could do any of them by accident:

- **Scripts and build tools.** `./deploy.sh`, `make deploy` and `npm run deploy` aren't opened, even if they run `kubectl delete`.
- **Other clients.** `curl` to the API server, client libraries, `oc`, `k9s`, `argocd`, `flux`, `terraform`, `helmfile` and `kustomize` plugins aren't checked. `oc` can be added as an alias.
- **Other tools of Claude Code.** An MCP server for Kubernetes doesn't go through the shell. Commands that a skill runs while it loads need [another hook](#commands-in-skills).
- **A renamed or copied `kubectl`,** and aliases or functions from your shell's startup files that aren't in the config.
- **Its own settings.** Claude can edit the config, the Claude Code settings or a kubeconfig, if you let it.
- **A project's settings.** A repository's `.claude/settings.json` can [turn off all hooks](https://code.claude.com/docs/en/hooks#disable-or-remove-hooks) once you trust the folder, or set variables such as `KUBECONFIG`.
- **Commands in quotes** that go to a program kubebrake doesn't know. It checks those that start with `kubectl`, as in `nix-shell --run 'kubectl delete ns web'`, but can't tell a command from a sentence in every case.
- **GitOps.** A `git push` can delete things in production too.

And it can be wrong about the cluster:

- The hook sees the environment that Claude Code was started with. It doesn't see a `KUBECONFIG` that is set by `CLAUDE_ENV_FILE` or by a tool such as direnv.
- The kubeconfig can change between the check and the command.
- Names are all it has. A production cluster with a harmless name counts as "other", or as safe if it matches that list.
- It doesn't look at namespaces. A `production` namespace in a shared cluster gets no extra protection.
- A quoted variable such as `"$POD"` is taken for a name, although it could contain a flag.

## Use RBAC too

Give Claude its own identity that can only read production. Then a bypass doesn't matter. For example, with a user or group from your identity provider:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: claude-read-only
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: view # can't read secrets
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: Group
    name: claude-read-only
```

Start Claude Code with a `KUBECONFIG` that has only this identity in it.

## Commands in skills

A skill can run shell commands [while it loads](https://code.claude.com/docs/en/skills#inject-dynamic-context), and Claude Code calls a different hook for those. To check them too, copy the entry under `PreToolUse` in your settings to `PreSkillShellCommand`, with `Bash|PowerShell` as the matcher. This needs Claude Code 2.1.332 or later. That hook can't ask, so "ask" blocks the command there. `install` doesn't add it, because older versions show a warning for it, and `uninstall` doesn't remove it.

## Alternatives

- [DeployShield](https://github.com/matanryngler/deployshield) guards many more tools, such as `aws`, `terraform` and `psql`, for Claude Code and Gemini CLI. It also knows contexts. It blocks or allows, and doesn't ask.
- [opskit-guard](https://github.com/runopskit/opskit-guard) blocks every change on every cluster, and keeps a log that shows if it was edited.
- [lockhinator/kubectl-guard](https://github.com/lockhinator/kubectl-guard) is a wrapper around `kubectl` with approvals and an audit log. It works with any agent, and with people.
- [sivchari/kubectl-guard](https://github.com/sivchari/kubectl-guard) is a `kubectl` plugin that protects the contexts you pick.

kubebrake does one thing: `kubectl` and `helm`, with a different answer for each cluster. It also matches cluster names and server addresses, follows context switches within a command, and asks when it isn't sure.

## Working on it

```bash
make test   # every test, with the race detector
make lint   # needs golangci-lint
make fuzz   # random input for 20 seconds
```

Two tests run the decisions table in a real Bash and a real zsh, with a fake `kubectl` and `helm` that write down how they were called, once with every call working and once with every call failing. They then check that the hook didn't miss a call. The tests use made-up kubeconfig files in a temporary home folder, and never read yours.

The tests call the hook with input in [the documented format](https://code.claude.com/docs/en/hooks#pretooluse-input), and install and remove it in a temporary home folder. On a laptop, a call takes about 6 ms.

The hook was also tried by hand in Claude Code 2.1.355 on macOS, in `claude -p` runs with a fake `kubectl`. A local script stood in for the model and asked for the commands, so this shows what Claude Code does with the hook, and not how Claude reacts to it:

- A read ran, a destructive command was blocked, and "ask" was denied because nobody could answer.
- In `bypassPermissions` mode, "deny" and "ask" both stopped the command too.
- With the hook's program missing, the command was blocked.

The permission prompt of an interactive session has not been tried.

## License

[Apache 2.0](LICENSE)

# Changelog

Notable changes are listed here, in the style of [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). Versions follow [Semantic Versioning](https://semver.org/).

## [Unreleased]

## [0.1.0] - 2026-12-24

### Added

- A PreToolUse hook for Claude Code that allows, asks about or denies `kubectl` and `helm` commands, depending on what they do and which cluster they go to.
- A config file for production and safe clusters, the policy, aliases and plugins.
- `kubebrake install` and `uninstall`, which change only their own entry in the settings.
- `kubebrake check`, which explains the decision for a command without running it.

[Unreleased]: https://github.com/hellosyed/kubebrake/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/hellosyed/kubebrake/releases/tag/v0.1.0

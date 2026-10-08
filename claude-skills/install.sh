#!/usr/bin/env bash
# Make the skills in this folder available to Claude Code for the current user by
# symlinking them into ~/.claude/skills (edits in the repo take effect directly).
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
mkdir -p ~/.claude/skills
for skill in "$here"/*/; do
  name="$(basename "$skill")"
  target=~/.claude/skills/"$name"
  if [ -e "$target" ] && [ ! -L "$target" ]; then
    echo "skip $name: $target exists and is not a symlink"
    continue
  fi
  ln -sfn "${skill%/}" "$target"
  echo "linked $target -> ${skill%/}"
done

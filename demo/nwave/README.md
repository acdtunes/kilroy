# nwave (demo placeholder)

> **The substrate moved.** This directory was the development home for the
> nwave-on-kilroy proof-of-concept. The substrate now lives in its own
> repository so it can be installed once and used from any project's
> Claude Code session.

## Where it lives now

```
~/IdeaProjects/nwave-on-kilroy/
```

Install:

```bash
cd ~/IdeaProjects/nwave-on-kilroy && sh install.sh
```

This copies `skills/nw-kilroy-deliver/` into `~/.claude/skills/`, making
`/nw-kilroy-deliver <feature-id>` discoverable from any Claude Code session.

## Why a separate repo

- The substrate is a Claude Code skill (instructions + scripts), not a
  kilroy feature. It would be wrong to ship it inside the kilroy binary.
- Reusable across any project (not just kilroy) — `mayor-deliver.sh`
  uses `$PWD` as the target project, not `kilroy/`.
- Versioned independently. `cd ~/IdeaProjects/nwave-on-kilroy && git pull && sh install.sh`
  to update.

## What's still here

- `_archive/` — old prototype files from the linear-pipeline iteration,
  preserved for history. Safe to delete once you stop referring to them.

## Design log

The full design log (architectural decisions + the discussion that
produced them) is in beads, stealth-mode in this kilroy repo:

```bash
bd show kilroy-reu              # epic
bd children kilroy-reu          # 22 closed decisions + 0 open questions
```

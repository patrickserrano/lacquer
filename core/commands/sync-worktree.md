---
description: Update current worktree from main branch
allowed-tools: Bash(git *)
---

Safely update the current worktree with latest changes from main.

## Prerequisites

- Must be in a git worktree (not the main working directory)
- Working directory should be clean (no uncommitted changes)

## Steps

1. Verify we're in a worktree: `git worktree list`
2. Check for uncommitted changes: `git status --porcelain`
3. If changes exist, warn user and STOP
4. Fetch latest: `git fetch origin main`
5. Merge main into the current branch: `git merge origin/main`
6. Report result

## On Conflict

If merge conflicts occur:
1. Report conflicting files
2. Abort the merge: `git merge --abort`
3. Suggest manual resolution

## Safety

- Never force push
- Never rebase: a pushed branch is updated by merging
- Never modify main branch
- Always preserve local commits

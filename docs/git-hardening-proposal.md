# Proposal: hardened Git invocations in Paseo

Status: proposal for Paseo core. The KubePools plugin can't change Paseo's own Git calls.

## Problem

With a workspace, an agent runs in a container that shares a workspace's checkout and its Git metadata with the daemon. Paseo runs Git in that checkout as the daemon: `git status` and `git diff` for the UI, `git worktree add` and `remove`, fetches of the base branch, and branch creation. Git runs programs named in files the checkout controls, so whatever can write those files can run code as the daemon, with its credentials.

The KubePools plugin mounts the dangerous files read-only in workspace pods (see [Git metadata protection](setup-advanced.md#git-metadata-protection)). One path stays open, because the workspace's own index must stay writable:

1. The workspace adds a gitlink to its index: `git update-index --add --cacheinfo 160000,<commit>,sub`.
2. It creates `sub/.git` in the worktree, a repository whose config sets `core.fsmonitor` (or `core.hooksPath`, or a filter).
3. Paseo's next `git status` in that workspace checks the submodule for changes and runs Git inside `sub`. That Git reads `sub/.git/config` and runs the program as the daemon.

The same applies to any repository Paseo opens on behalf of a workspace, if an agent could write it with the daemon's permissions in any other way.

## Proposal

Run every Git command that Paseo starts on a workspace with these settings. The plugin's `runSafeGit` (`plugin/server/safe-git.ts`) applies these and more, reading the repository's configuration first and pinning every key that would run a program.

Command-line config, which takes precedence over repository config and is inherited by every Git process the command starts, including submodule recursion:

```
-c core.hooksPath=/dev/null
-c core.fsmonitor=false
-c submodule.recurse=false -c fetch.recurseSubmodules=false
-c diff.ignoreSubmodules=all -c status.submoduleSummary=false
-c protocol.allow=never -c protocol.https.allow=always -c protocol.http.allow=always
-c protocol.ssh.allow=always -c protocol.git.allow=always -c protocol.file.allow=user -c protocol.ext.allow=never
-c credential.helper=  (then -c credential.helper=<each helper from the user's system and global config>)
-c core.askPass=<the user's global value, or empty>
-c safe.bareRepository=explicit
```

Environment, which takes precedence over any config:

```
GIT_SSH_COMMAND=<the user's GIT_SSH_COMMAND, else global core.sshCommand, else GIT_SSH, else ssh>
GIT_PROXY_COMMAND=<the user's value, else empty>
GIT_TERMINAL_PROMPT=0
GIT_OPTIONAL_LOCKS=0
GIT_NO_REPLACE_OBJECTS=1
```

`GIT_NO_REPLACE_OBJECTS` matters because `refs/replace` sits under refs a workspace can write: a replace ref swaps any commit, tree or blob Git reads.

Read the user's settings with `git config --system|--global --get-all <key>` outside any repository. Never read them from the workspace.

For a linked worktree, set `GIT_DIR`, `GIT_COMMON_DIR` and `GIT_WORK_TREE` to directories Paseo verified: the `.git` file must point into `<common dir>/worktrees/<name>`, whose `gitdir` file must point back at the checkout. Never follow the checkout's `.git` file or a `commondir` file without that check.

Add `--ignore-submodules=all` to `git status` and `git diff` where submodule state isn't needed.

Before running Git in a workspace, refuse while a symlink sits where Git writes in place: the worktree's admin directory (`FETCH_HEAD`, `COMMIT_EDITMSG`, `MERGE_MSG`, the sequencer's files), and the reflog, ref and object trees. Git appends to reflogs and truncates those files through symlinks, so a workspace could otherwise make Paseo write into any file the daemon can write. `runSafeGit` does this check.

## Base and object integrity for new worktrees

A pool-backed workspace shares the repository's `refs` and `objects` with the daemon. Paseo creates a new worktree from `refs/heads/<base>` or `refs/remotes/origin/<base>` without fetching or checking either, and Git doesn't re-hash objects on read. A workspace can therefore move the base branch to a commit it wrote, or store other content under an existing object ID. The next workspace, local or pool-backed, then checks out that content, and Paseo's `worktree.setup` runs it on the daemon.

Proposal, for workspaces created from a base branch:
1. Resolve the base on the remote, not from local refs: fetch `refs/heads/<base>` from origin with the daemon's credentials into a Paseo-private ref namespace or repository (a commit-only fetch, `--filter=tree:0`, is enough to check ancestry), and create the worktree at that commit.
2. Before running `worktree.setup`, re-hash every object of the base commit (`rev-list --objects --no-walk <commit>` piped to `cat-file --batch`) and compare the checkout with its tree through a scratch index; refuse on any mismatch. The KubePools plugin does both for its own setup (`plugin/server/verify-checkout.ts`): about 3 s for 100,000 objects, 6 s for a first commit-only fetch of 83,000 commits.
3. Set `GIT_NO_REPLACE_OBJECTS=1` for every Paseo Git call.

## Not covered by command-line config

- Repository-config filters (`filter.<driver>.clean`, `smudge`, `process`) and URL-scoped credential helpers (`credential.<url>.helper`) can't be reset generically. The read-only repository config, the protected `.git` pointer and refusing `extensions.worktreeConfig` remove the ways a workspace could define them.
- `include.path` in the repository config is honored. Includes should point outside any workspace.

## Compatibility

These settings change nothing for repositories without hooks, fsmonitor or submodules. Users relying on repository hooks for Paseo-initiated operations, or on submodule recursion in Paseo's status view, would lose that. An opt-out per trusted, local project could keep it.

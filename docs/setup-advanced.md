# Advanced installation and operations

Start with the [install guide](setup.md).

### Prepare shared storage and a pool

The daemon and the workspace pods need concurrent access to the same files. Use a ReadWriteMany volume when they can run on different nodes. Pre-create the PVCs in the controller namespace and make the paths writable by the UID and GID in the workspace image.

For a PVC mounted on the daemon at `/srv/paseo/worktrees`, a worktree at `/srv/paseo/worktrees/feature` is mounted in the pod at that same absolute path from the PVC subdirectory `feature`. Use a mapping's `subPath` when the daemon's base directory corresponds to a subdirectory of the claim. Paths must sit below the configured base directory.

Linked Git worktrees also need a `repository` mapping. The controller mounts the common Git directory at its original absolute path so the worktree's `.git` pointer resolves. It also mounts the source checkout that holds that `.git` (Paseo's `$PASEO_SOURCE_CHECKOUT_PATH`) read-only at its own path, in the main container, because project setup and teardown scripts often run from it. For example, `paseo.json` may run `bash "$PASEO_SOURCE_CHECKOUT_PATH/.paseo/setup-worktree.sh"`. The checkout's working tree is readable from the workspace, including untracked and ignored files such as `.env` files, local credentials or files that tools like asdev write under the checkout (for example `secrets/netrc`). Keep secrets the workspace must not read out of the daemon's main checkout. Everything nested below the checkout is readable too, so the controller skips this mount when the checkout would contain worktrees, the shared home or other mapped storage (for example worktrees kept under `<repo>/.worktrees`), or would be the whole repository volume (`.git` directly at the repository base with no volume subPath). In those layouts, setup scripts cannot use `$PASEO_SOURCE_CHECKOUT_PATH` in the workspace, and the Docker admission policy denies the pod. Keep worktrees and repositories in separate trees. After upgrading, the controller replaces unclaimed warm pods built by an older version; assigned pods keep their mounts until they are stopped and relaunched. The checkout's `.git` is read-only too, except what commits and fetches write (see [Git metadata protection](#git-metadata-protection)). A script that needs to write into the source checkout's working tree fails with a read-only file system error, so do such work on the daemon beforehand. The repository mapping may use the same PVC with a different base or subdirectory. Use an image containing a POSIX shell, `env`, Git, and the tools your agents require. Provide image pull secrets, resources, sidecars and pod placement through the [shared workspace block or the pool](#pool-wide-settings-and-pools) where needed. Use the public alias `standard` so Paseo can preselect it when authorized. Standard containers run with privilege escalation disabled, all capabilities dropped and the runtime default seccomp pool. Workspace pods do not mount a ServiceAccount token.

Set CPU, memory and ephemeral-storage requests and limits in `container.resources` for the main container, `sidecars[].resources` for ordinary sidecars, `docker.resources` for the managed Docker sidecar, and `podSpec.initContainers[].resources` for init containers. The Pools table lists these administrator-configured values per container starting with controller and plugin v0.5.6. **Unset** means the field is omitted from the container configuration. Kubernetes admission can supply defaults. **Unavailable from controller** means the controller did not return resource metadata.

Set `warmPoolCount` (0–64) in the root `poolDefaults` block, or in a backend's pool to override it, to keep that many warm pods for each backend pool. Each warm pod mounts one checkout prepared for **New workspace**; see [Warm pods and prepared checkouts](#warm-pods). Omit it or set it to `0` to start every workspace cold.

Ephemeral storage covers local pod storage usage such as writable layers, logs and disk-backed `emptyDir` volumes. Persistent worktrees and repositories use shared RWX PVCs. `docker.sizeLimit` caps the separate Docker state `emptyDir` volume and is configured separately from container ephemeral-storage requests and limits.

Treat each pool's storage roots as authorization boundaries. A token holder may request worktrees and repository metadata anywhere below the roots of its permitted pools. Use separate storage roots for mutually untrusted daemons. Tokens partition pod operations by principal. The shared checkout and common Git directory remain writable from both the daemon and pod. Use dedicated credentials inside workspace images or administrator-managed mounts where Git or package registries require them. Forwarded command environment values and arguments are present in Kubernetes exec requests and can appear in API audit logs.

### Git metadata protection

A workspace's main container runs as the daemon's UID and shares the checkout's Git directory. The daemon, the Paseo plugin, Paseo itself and you later run Git in the same checkouts with the daemon's credentials. Any Git file that names a program would therefore let a workspace run code as the daemon:
- hooks;
- the repository config: `core.hooksPath`, `core.fsmonitor`, `core.sshCommand`, filters, credential helpers, includes;
- `info/attributes`;
- submodule repositories;
- a planted `commondir` file;
- a `.git` pointer or another worktree's metadata redirected to a repository the workspace controls.

So every workspace pod, for every pool, mounts the Git directory read-only and only what ordinary Git work writes read-write:

| Layout | In the main container |
| --- | --- |
| Linked worktree (`.git` file, how Paseo creates workspaces) | The Git directory is read-only. `objects` and `refs` are read-write. Reflogs (`logs`) are pod-local. `worktrees/` is a pod-local empty directory, so other workspaces' metadata stays out of sight and nothing written there reaches the daemon. The workspace's own `worktrees/<name>` (HEAD, index) is read-write, except its `commondir` and `gitdir` files and its pod-local `logs`. The checkout's `.git` file is read-only. |
| Standalone checkout (`.git` directory) | `.git` is a read-only mount, so it can't be written or renamed away. `objects` and `refs` are read-write, and reflogs are pod-local. Its HEAD and index live in `.git` itself, so Git in such a workspace is read-mostly: status, log, diff and creating branches work; commits and fetches don't. The plugin logs a warning when it launches one. |
| Not a Git checkout | Nothing. |

In a linked worktree, `git commit`, `git fetch`, `git status` and branch work run as before. The following operations are restricted inside a workspace.
- anything that writes the repository config: `git config`, `git remote add`, `git push -u`. Use `git push origin HEAD`.
- packing refs: `git gc` and `git pack-refs`;
- deleting a packed branch or pruning packed remote branches: `git branch -d`, `git fetch --prune`;
- shallow fetches that change the shallow boundary.

Replace refs (`refs/replace`) would make Git read other objects than those named, including Paseo's own Git on the daemon, so `refs/replace` is a read-only mount inside the writable `refs`, in the repository, in a standalone checkout's `.git` and in every submodule repository. The plugin creates it, and refuses a repository that already has replace refs (loose or packed): review them with `git replace -l` and delete them with `git replace -d` on the daemon. The plugin's own Git also ignores replace refs (`GIT_NO_REPLACE_OBJECTS`). `git replace` therefore fails in workspaces.

Reflogs written in a workspace stay in the pod: the daemon's Git appends to a reflog through any symlink in its path, so a workspace must never be able to place one there. Workspaces turn off automatic gc and maintenance (`gc.auto=0`, `maintenance.auto=false`, set in the main container's environment), so no commit or fetch tries to pack refs in the read-only Git directory. They're appended to any `GIT_CONFIG_COUNT`/`GIT_CONFIG_KEY_n`/`GIT_CONFIG_VALUE_n` you set in `poolDefaults.container.env` (for example a `url.*.insteadOf`), which keep their values and numbers. Those entries must be literal values, with a key and a value for every number below the count; the controller refuses anything else at startup. Every `GIT_*` variable the pod sets, and `GIT_SSH_COMMAND`, `GIT_SSH`, `GIT_CONFIG_PARAMETERS`, `GIT_CONFIG_SYSTEM`, `GIT_CONFIG_NOSYSTEM` and `GIT_CONFIG_GLOBAL`, keep the pod's values over what a launch forwards from the daemon's environment. Changes the daemon makes to the Git directory while a workspace runs are visible in it, except a rewritten `config` (after a relaunch) and reflogs.

Because a workspace doesn't see other workspaces' worktree metadata, Git there doesn't know about their HEAD, index or reflogs:
- `git prune` or `git repack -a -d` in a workspace can delete objects that only another workspace's index or detached HEAD still uses (`git gc` itself fails, as above);
- `git checkout` and `git branch -D` don't refuse a branch checked out in another workspace.

The Paseo plugin sends the layout with each launch, and checks every launch and every warm pod first. It creates `objects`, `refs`, `logs`, `worktrees` and the workspace's admin `logs` as the daemon user, so the kubelet never creates them as root. It refuses when:
- the checkout's `.git` file, or its worktree metadata, doesn't point back at the checkout. Run `git worktree repair` on the daemon.
- the repository sets `extensions.worktreeConfig`, which would make the workspace's `config.worktree` writable. Unset it.
- a protected file or directory is a symlink or has another hard link, or `hooks`, `info`, `modules` or a hook links into storage a workspace can write (any checkout of the repository, or the Git directory's `objects`, `refs`, `logs` and admin directories). The read-only mount covers one name, but the daemon would reach the same file through another. A workspace from before this release could have left such links. Restore real files. Links elsewhere, as dotfile managers make, are fine.
- the repository uses reftable ref storage, which workspaces can't update.
- the config includes a file a workspace can write: in any checkout of the repository, or in the Git directory's `objects`, `refs`, `logs` or admin directories. The checks don't know about read-write shared-home or optional mounts, so keep includes, hooks and `core.hooksPath` out of paths any pool mounts read-write.

A `core.hooksPath` or `core.fsmonitor` where a workspace can write, such as husky's `.husky`, doesn't block a launch. The workspace keeps using those hooks in the pod, and the plugin's Git never runs them. The plugin logs a warning, because Paseo's own Git may still run them on the daemon. An absolute `core.hooksPath` outside the checkouts, such as the repository's own `.git/hooks`, is unaffected.

Every Git command the plugin runs as the daemon goes through one hardened helper (`runSafeGit` in `plugin/server/safe-git.ts`). It pins hooks, fsmonitor, command-running config and extra transports off, and ignores replace refs (`GIT_NO_REPLACE_OBJECTS`), which a workspace could write under `refs/replace` to swap any object the daemon's Git reads. It takes credential, ssh and TLS settings from the daemon's own config. It refuses to run while a symlink sits where Git writes in place: the admin directory's files (`FETCH_HEAD`, `COMMIT_EDITMSG` and the like), `refs`, `logs` and `objects`. A workspace racing to plant one between the check and Git's write can occasionally win; the plugin's own writes to a workspace's admin directory finish before that workspace runs any code. A symlinked `HEAD` (`core.preferSymlinkRefs`) or an `objects` directory linked to shared storage makes the plugin refuse the repository.

Admission enforces the mounts. Every backend's session-claim policy denies workspace pods without them, and the Docker guest guard pins them exactly. The controller reports the layout in the workspace status. The plugin refuses a workspace without it, which catches a Gateway or controller from before this release.

Limits:
- Paseo's own Git calls (status, diff, worktree creation) run outside the plugin and aren't hardened yet. Two paths stay open through them:
  - a workspace can add a submodule gitlink to its own index next to a nested repository whose config runs code, and Paseo's `git status` in that workspace would recurse into it;
  - they also run a `core.hooksPath` inside the checkout;
  - they write through symlinks a running workspace plants in its own admin directory, such as `COMMIT_EDITMSG` or `FETCH_HEAD`, or in `refs` and `objects`, if you run Git in that workspace on the daemon.

  Until Paseo runs its Git with the same settings (see [the proposal](git-hardening-proposal.md)), review unexpected submodules and hooks before working in a pool-backed workspace on the daemon.
- Paseo creates local (local) workspaces from `refs/heads/<base>` or `refs/remotes/origin/<base>` without fetching or checking them, and reads objects without re-hashing them. Workspaces of the same repository can write both, so a local workspace created after a workspace moved a branch or replaced an object checks out content that workspace chose, and Paseo's own `paseo.json` setup runs it on the daemon. The plugin's worktree setup verifies its base and files (see [worktree setup](#submodules-and-worktree-setup)); Paseo's local workspaces don't. Until Paseo does (see [the proposal](git-hardening-proposal.md)), create local workspaces of such a repository from a fresh fetch, and check `git log origin/<base>` against the remote.
- In a directory outside a Git checkout, an agent can run `git init` and write any config. Git run there later on the daemon would read it. Don't run Git on the daemon in that directory after letting agents use it in a workspace.
- The privileged Docker sidecar can remount anything in its pod, so these mounts don't contain a Docker workspace. Grant Docker only to trusted workspaces, as before.

**Upgrade.**
1. Upgrade the Paseo plugin, the Gateway and the controllers together. Controllers refuse launches from older plugins, which don't report the layout. The plugin refuses workspaces from older Gateways or controllers.
2. Stop every running workspace. Pods started before the upgrade keep a writable Git directory. Relaunching one is refused with a message to stop it. Unclaimed warm pods are replaced automatically.
3. Audit repositories used by workspaces before the upgrade:
   - their `config` and `hooks/`;
   - `commondir` files directly in the Git directory;
   - symlinks or hard links among them, and symlinks in `logs`, `refs`, `objects` and worktree admin directories.

   The launch checks catch links but not content.

### Submodules and worktree setup

**Submodules.** In a linked worktree, each initialized submodule (recursively, up to 128) gets the same treatment as the workspace itself. Its repository under `.git/modules/<path>` is read-only, except `objects` and `refs`, which are read-write. Its reflogs are pod-local. Its admin directory for this workspace (`worktrees/<name>`) is read-write, except `commondir`, `gitdir` and its pod-local `logs`. So `git commit`, `git fetch` and branch work run inside a submodule as in the superproject. Each submodule's `config`, `hooks` and other admin directories stay read-only, with the same limits as [above](#git-metadata-protection).

The plugin finds submodules from `.gitmodules` and checks each one before every launch:
- its checkout must be a real directory inside the workspace;
- its `.git` file must point under `.git/modules`;
- its admin directory must point back at it.

A submodule that fails a check is refused, like the workspace itself. Over 128 submodules, launches are refused.

A pod mounts the submodules that existed when it started. One initialized later stays read-only in that pod: agents are told, and stopping the workspace (KubePools → Workspaces) and relaunching makes it writable. A standalone checkout's submodules stay read-only, and agents in it are told that Git is read-mostly.

Measured in kind, with 50 submodules (one nested): a cold pod starts in 3.1 to 4.2 s, against about 2.1 s without submodules.

**Worktree setup.** A workspace can't create submodule worktrees: `.git/modules` is read-only there. Paseo's workspace setup scripts run inside the workspace too. For repositories that need it, the daemon can run a setup command once in each new workspace, before anything runs there. Configure it in KubePools → Gateway → Worktree setup, per repository:

| Field | Meaning |
| --- | --- |
| Repository | `host/owner/repo`, matched on the source checkout's `origin`, or the source checkout's absolute path |
| Command | The argv, as a JSON list, run without a shell, such as `["asdev", "worktree", "adopt"]` |
| Pools | Optional `<connection>/<pool>` list; every pool when empty |
| Timeout | Seconds, 10 to 7200 (default 600) |

The command runs on the daemon, as the daemon user with its Git and credentials. Its working directory is the new worktree, with `PASEO_WORKTREE_PATH` and `PASEO_SOURCE_CHECKOUT_PATH` set. It runs repository code outside any workspace, so the setting only comes from the plugin's settings on this host, never from a Gateway, a pool or a file in the repository.

How it runs:
- It starts as soon as the workspace is created and its checkout reached its base, and runs once per workspace.
- It runs only while no workspace process has run in the worktree, so the worktree holds committed content only. A warm pod that only mounts it doesn't count.
- When it succeeds, the plugin launches the workspace with the new submodules mounted. The controller replaces any Pod started without those mounts before running a command.
- Launches wait for it. The hook waits as long as Paseo allows. Then the launcher waits, printing `workspace setup in progress (N s)`, up to the timeout for terminals, commands and Claude. For other agent providers, which give up on a slow start by themselves, it waits 25 s and then says to send the message again when the workspace shows Ready.
- The workspace row shows Setting up…, Ready or Setup failed.
- A failure stays failed, with the end of the command's error output (values that look like credentials are masked). Launches in that workspace fail until you fix the cause and press Retry setup in KubePools → Workspaces. It is never retried automatically.
- A setup still running when the daemon restarts is marked failed. Once anything ran in the worktree, setup never runs there again, even on retry; run it yourself on the daemon, or create a new workspace.
- The record is removed when the workspace is archived.

**What setup verifies first.** Workspaces of the same repository can write its `objects` and `refs`: they could move the branch a new workspace is created from, or store other content under an existing object ID (Git doesn't re-hash objects it reads). So before the command runs, the plugin:
1. checks that the worktree's commit is in the history of origin's base branches: origin's default branch, or the entry's **Base branches**. It keeps a commit-only copy of those branches (no files) in `~/.paseo-sandbox/verified/` on the daemon, fetched only from origin with the daemon's credentials, which workspaces never see. Protect those branches: anyone who can push to them, including a workspace with a push-capable SSH key, chooses what setup runs. `*` accepts any commit origin serves, which a workspace holding a push-capable key can add;
2. reads the commit and every tree under it once, re-hashing each and parsing them itself (nothing else Git reads from the shared objects, such as a commit-graph, is trusted), then hashes every file and link in the worktree and compares them with those entries, refusing changed, missing or extra files and changed modes. Files that a trusted Git LFS or git-crypt filter maps to their blob are accepted. Everything else must match byte for byte: `.gitattributes` files, and files with `ident` or end-of-line conversion, which map many contents to one blob. This takes about 3 s for 100,000 files.

For example, workspaces based on pull-request branches that aren't on the default branch yet need `"baseBranches": ["*"]` in their entry. Setup then accepts any commit origin serves by ID, never one only the shared repository has, and still checks the files. The daemon log names the guarantee each setup ran with: level 2 for a base branch's history, level 1 for `*`.

A failure leaves setup failed, with Retry, and names what didn't match. Origin must be reachable over https or SSH.

Not covered: submodule content. The check stops at gitlinks, and the setup command checks submodules out itself, from `.git/modules/<path>`, whose objects and refs workspaces can write (a fetch doesn't replace objects it already has). So setup may run submodule content a workspace tampered with. For repositories whose submodules hold code the command runs, prefer a command that fetches submodule commits fresh from their origin into a new location, or treat setup as trusting those workspaces.

The command must be idempotent: a retry runs it again on a worktree it may have partly set up. For example, `asdev worktree adopt` must do nothing when the worktree is already adopted.

Paseo's launch hooks have a fixed 30 s timeout, so a first agent may have to be sent again. [A proposal for Paseo](paseo-deferred-launch-hook.md) would let a launch wait for preparation.

### SSH keys in workspaces

**Security trade-off.** With this on, which is the default, any agent in any workspace can read the daemon's private SSH key and use it from inside the pod. It can also copy the key out. Use a dedicated deploy or machine key with the narrowest repository access that works, rather than a personal key. Keep only that key where workspaces look, or turn the feature off.

Workspaces mount the daemon's SSH keys from the [shared home](#optional-shared-daemon-home), so agents can use Git over SSH with the daemon's access. It's set once for all backends:

```yaml
poolDefaults:
  ssh:
    enabled: true          # the default; false removes every SSH mount and the Git config
    path: .ssh             # on the shared-home claim, the daemon's ~/.ssh by default
    hosts: [github.com]    # hosts, or host/owner prefixes, whose remotes go over SSH
```

`hosts` entries are a host (`github.com`: every repository there) or a host and owner prefix (`github.com/example-org`, `gitlab.example.com/group/subgroup`: only repositories under it). For example, `hosts: [github.com/example-org, github.com/engineering-example]` sends those two organizations over SSH and leaves other GitHub repositories to the image's own Git settings. Any matching repository the key can write to is pushable from every workspace: scope `hosts` and the key's access to what agents may push to directly.

To expose a dedicated key only, put it in its own directory, such as `~/.ssh/kubepools/` with its `.pub` and a `known_hosts`, and set `path: .ssh/kubepools`.

SSH keys need a shared home; without one they stay off, and the release notes warn.

**What a workspace gets.** Before each launch and warm pod, the Paseo plugin lists that directory. It reads names and file metadata only, never contents. It offers:
- private keys named `id_*` that have a matching `.pub`;
- those `.pub` files;
- `known_hosts`;
- `config`.

Agent sockets, `authorized_keys` and anything else in the directory are never mounted, and nothing is mounted without a private key.

Each file is mounted read-only, by itself, at `~/.ssh/<name>` in the main container. The Docker sidecar, other sidecars and init containers never get them. The main container also gets a generated Git config, which `GIT_CONFIG_SYSTEM` points at. That config:
- sends `https://<host>/<owner>/…`, `ssh://git@<host>/<owner>/…` and `git@<host>:<owner>/…` URLs of each configured scope to `git@<host>:<owner>/…`;
- then includes the image's own `/etc/gitconfig`, whose other settings (`safe.directory`, credential helpers, other rewrites) still apply;
- runs ssh with `StrictHostKeyChecking=yes` and `BatchMode=yes`.

Git rewrites a URL once, with the longest matching `insteadOf` prefix, and on a tie with the rule it read first. Because the generated rules come first and also map the SSH forms, an image rule in the other direction, such as `url."https://github.com/".insteadOf = git@github.com:`, doesn't send configured scopes back to https. Outside them it still applies, and pushes are mapped the same way (`pushInsteadOf`). Matching is literal: owner names are case-sensitive, and URLs with a user name, a port, or another scheme (`https://user@github.com/…`, `ssh://git@github.com:22/…`, `git://`) aren't rewritten, so they use https or the image's own rules. Before v0.8.15, such an image rule won for `git@` and `ssh://` URLs, so submodules with SSH URLs went to https.

With a shared home, the chart mounts the daemon’s `~/.gitconfig` read-only at `/home/paseo/.gitconfig`, even when SSH is disabled. Workspace processes can read any embedded credentials. Ensure the file exists on the claim or set `controller.poolDefaults.sharedHome.gitConfig: false` to skip this default. An explicit mount at that destination takes precedence.

A `core.sshCommand` or `url.*.insteadOf` in a mounted `~/.gitconfig` takes precedence over it. Every https fetch from a configured host, including public dependencies, then uses the key.

**Refused or skipped.** The plugin refuses the launch while a private key can be read or written by group or others: run `chmod 600` on it. It leaves out, with a warning, any file that is a symlink, isn't a regular file, isn't owned by the daemon user, or has other hard links, and a `config`, `known_hosts` or `.pub` writable by others (`chmod go-w`). A key is left out with its `.pub`. ssh in the workspace runs as the daemon's UID, as the shared home requires, so 0600 keys work over the read-only mount.

**Warned.** A configured host missing from `known_hosts` is named in a warning, with no key or fingerprint. Git over SSH to it fails in workspaces until you add it on the daemon, for example `ssh-keyscan github.com >> ~/.ssh/known_hosts`, after checking the fingerprint.

The admission policies allow these mounts only read-only and only in the main container. The Docker guest guard also denies them, and every backend's session-claim policy denies the Git config, when the backend doesn't enable SSH. `poolDefaults.ssh.path` may not overlap another shared-home mount, worktree or repository storage, or Paseo's and the harnesses' directories, so nothing else exposes the SSH directory to a workspace.

The daemon's environment can't override the workspace's Git config: `GIT_CONFIG_SYSTEM`, `GIT_CONFIG_NOSYSTEM`, `GIT_CONFIG_GLOBAL`, `GIT_CONFIG_COUNT`, `GIT_CONFIG_PARAMETERS`, `GIT_SSH` and `GIT_SSH_COMMAND` keep the workspace's own values.

The daemon's `config` is mounted as it is. Settings that refer to things a workspace doesn't have don't work there:
- an `IdentityFile` not named `id_*`;
- `Include` files;
- a `ControlPath` under `~/.ssh`;
- a `ProxyCommand` the image lacks.

Keep a dedicated directory with a simple `config`, or none, for workspaces.

A running workspace keeps the files it started with until it is relaunched. Unclaimed warm pods are replaced when the files change. To rotate a key, replace it on the daemon and relaunch running workspaces. Before deleting a key, stop workspaces that mount it: a missing file at a mounted name makes the kubelet create an empty directory there, which the plugin then skips with a warning.

**Upgrade.** Enabling SSH (the default when a shared home is configured) changes every pool's settings. Workspaces running before the upgrade are replaced at their next launch (see [When a pool changes](#pool-change)), and warm pods are replaced. Check key permissions (`chmod 600 ~/.ssh/id_*`) first: a launch is refused while a private key is readable by others. Other unusual files, such as a symlinked `config` or a group-writable `known_hosts`, are skipped with a warning.

### Optional shared daemon home

The daemon can mount a ReadWriteMany NFS claim at `/home/paseo`. Workspace pods can use individual provider files from the same export. Enable this per authorized backend pool under `controller.pool`, in both Standard and Docker releases where needed. The workspace image must run the harness as a user with `HOME=/home/paseo` and matching UID/GID access. The claim must exist in each backend namespace that references it.

```yaml
worktree:
  claimName: paseo-home
  basePath: /home/paseo/.paseo/worktrees
  subPath: .paseo/worktrees
  pathDepth: 2                       # project ID / worktree slug
sharedHome:
  claimName: paseo-home
  providers:
    codex: true
    claude: true
```

This example assumes file-backed provider login and a claim rooted at the daemon home. Enable only the providers the installed harnesses require. Codex reads `config.toml` and, with file-backed login, `auth.json` under `CODEX_HOME` (default `~/.codex`). Claude Code uses `~/.claude/settings.json` and can use `~/.claude/.credentials.json` for file-backed login on Linux. Check the pinned build's effective `CLAUDE_CONFIG_DIR`, the location and need for its separate global `.claude.json`, and which files the build needs to write. Prefer keeping mutable Claude global state local to the pod. Adjust each source and destination and set the harness environment where your deployment uses custom paths. Keychain-backed logins require separate authentication configuration.

`sharedHome.providers: {codex: true, claude: true}` mounts five read-only files at their usual paths: `~/.codex/auth.json`, `~/.codex/config.toml`, `~/.codex/.credentials.json`, `~/.claude/.credentials.json` and `~/.claude/settings.json`. They come from the plugin's credential mirror described below. Add other disjoint files under `sharedHome.mounts` if needed.

#### Provider credentials in workspaces

With `sharedHome.providers`, workspaces never mount the daemon's own provider files. The Paseo plugin keeps a mirror of them in the daemon home under `.paseo-sandbox/credentials/`. The chart mounts each mirror file read-only into the main container, at the same path as the original, for example `/home/paseo/.claude/.credentials.json`. The plugin refreshes the mirror every few seconds and before each launch or command:

- Mirror files are rewritten in place, so a running harness sees each update. Claude Code re-reads its credentials when the file changes, within a session.
- Mapped credentials files lose every refresh token, at any depth, including Claude's MCP server logins. Claude's `.credentials.json` keeps only access tokens. Codex's `auth.json` gets an empty `refresh_token`, because Codex requires the field. Codex’s separate MCP OAuth store (`~/.codex/.credentials.json`) is copied unchanged, including refresh tokens. Every Codex-enabled pool can read the entire daemon MCP store. A read-only mount prevents edits to the mirrored file but does not prevent a workspace process from using its tokens.
- If the daemon's credentials file is removed, for example after a logout, the mirror is replaced with a logged-out `{}` file. A source that is a symlink, as dotfile managers create, is followed to the real file.
- The redacted content is built in memory and written once. If a mapped file can't be parsed, the plugin logs an error and leaves the mirror unchanged. It never copies a mapped file with its refresh token.
- The plugin never follows a symlink in the mirror: each mirror directory must be a real directory owned by the daemon user. It replaces an empty directory that kubelet left at a mirror path. If kubelet created mirror directories owned by root, because a pod started before the plugin wrote the mirror, the plugin logs an error and can't write there. Remove those directories as root, and the plugin recreates them on its next pass. The same check fails on an NFS export that maps the daemon user to another UID, for example with `all_squash`: export the daemon home so that the daemon keeps its own UID.
- The plugin refreshes the mirror every few seconds whether or not any pool has a warm pool, and waits at most a few seconds for it before a launch.

Policy rejects shared-home mounts of the daemon's own credential files (`.claude/.credentials.json`, `.codex/auth.json` and `.codex/.credentials.json`) and any mount of `.paseo-sandbox` other than a mirror file with `access: ro`. Use `sharedHome.providers` for provider files.

For model credentials, the daemon is the only process that receives refresh tokens. Both Claude and Codex rotate refresh tokens: a workspace holding a refresh token could otherwise make the daemon's next refresh fail, and Claude then clears its stored login.

A workspace cannot renew a model access token itself. If the daemon's harness doesn't run before the access token expires, workspace requests fail with the provider's "token expired" error until the daemon refreshes, for example the next time you use Claude or Codex on the daemon. For workspaces that must run unattended, use credentials that don't rotate and pass them as environment variables, which Paseo forwards to every workspace command:

- Claude: a long-lived token from `claude setup-token`, as `CLAUDE_CODE_OAUTH_TOKEN`, or `ANTHROPIC_API_KEY`.
- Codex: an API key, as `OPENAI_API_KEY`.

**Upgrade from v0.8.3 or earlier.**

1. If your values list provider files under `sharedHome.mounts`, replace those entries with `sharedHome.providers`, or point them at the `.paseo-sandbox/credentials/` mirror files with `access: ro`. The upgrade fails with a clear error otherwise.
2. Upgrade the Paseo plugin on the daemon first, so that the mirror exists before any v0.8.4 pod starts. A pod that starts while a mirror file is missing gets an empty directory at that path, and Claude or Codex reports that it isn't logged in until the pod is recreated.
3. Upgrade the backends.
4. Stop the workspaces created before the upgrade. They still mount the daemon's original files, refresh tokens included. Admission keeps admitting their metadata updates, so they keep running until you stop them.

Create `/home/paseo/.codex` and `/home/paseo/.claude` in the workspace image before switching to its runtime user. For example, with image user and group 1000, use `RUN install -d -m 0700 -o 1000 -g 1000 /home/paseo/.codex /home/paseo/.claude`. During image validation, run these checks as the workspace user for each enabled provider.

```sh
for dir in /home/paseo/.codex /home/paseo/.claude; do
  test "$(stat -c %u "$dir")" = "$(id -u)" && test -w "$dir" && test -x "$dir" || exit 1
done
```

As the daemon user, check that each selected source is a regular file with the expected numeric owner and group and is readable by the workspace identity. Match the daemon and workspace UID/GID or grant access to a dedicated shared group. Keep authentication files private. Run the checks against the mounted filesystem so NFS permissions are included.

Prepare the exact source files and directories, with their correct types, before enabling the pool. Use `access: ro` for private configuration and pre-provisioned credential files. Use `access: rw` only for a reviewed path that requires writes, such as a dedicated provider-only directory that contains no other daemon or harness state. A file mounted with `subPath` remains bound to its original inode when the source is atomically replaced. Recreate the workspace to pick up the replacement. Harnesses that need to rename files or write refreshed tokens need a separately reviewed writable directory layout. Coordinate refresh with a single writer during maintenance.

The controller limits these mounts to the main workspace container. The managed Docker sidecar receives the workspace worktree and its existing Docker mounts. Keep the Docker pool restricted to trusted workspaces with access to its privileged daemon. Leave `sharedHome` unset to retain the existing pod spec. Use a narrow worktree base and match `pathDepth` to your leaf layout. Keep any linked-Git mapping under its own reviewed root. Check every PVC and export mapping for aliases to protected data. Keep daemon configuration, session DB and side files, service credentials and other worktrees outside the selected sources. Review sources for symlinks, hard links and nested exports back to protected data, and keep selected provider files and their parents under trusted ownership.

#### Migrate an existing daemon home

1. In the reviewed infrastructure configuration, provision a private RWX export and stage an isolated copy target. Record the current daemon image, UID/GID, environment, volume and mount paths, and snapshot the existing home. Inventory source and destination metadata for mount selections without logging credential contents.
2. As a storage operator, seed the entire home into the staged target, including hidden files, preserving numeric ownership, modes, timestamps, symlinks, hard links, ACLs and extended attributes. For rsync, use `-aHAX --numeric-ids` with source and destination directory trailing slashes. Validate that the chosen NFS server and copy identity can preserve the metadata despite root squash. Investigate any preservation failures before cutover.
3. Pause launches, drain workspaces and stop the daemon and other writers. Take a consistent backup, then repeat the sync while the source is quiesced. Reconcile reviewed deletions on the dedicated target and check for a clean verification pass without printing file contents. Keep the original volume and snapshot for rollback.
4. Mount the target at the same daemon home path and start the daemon with selected workspace mounts still disabled. Keep launches paused. Validate ownership and access as the production UID/GID, daemon startup and session inventory, and the worktree and linked Git paths. Check effective harness paths and file types without dumping credentials. Check the exact workspace Pod and negative cases with [launch preflight](#launch-preflight), including guest and translated host admission where applicable. Verify that the pool allowlists grant only the intended daemons, and that any image warmers remain storage-free.
5. After the operator reviews the results, enable the selected mounts and reopen existing workspaces as approved. If validation fails, pause writers and remove the mount opt-in, then restore the previous daemon volume and settings. If the new volume accepted writes, snapshot it and reconcile them with the previous volume while both sides are quiesced before restoring service.

### Optional Docker pool for trusted workspaces

Define a separate pool with `docker.enabled: true` and a Docker-in-Docker image in `docker.image`. The main image needs the Docker CLI. The chart example includes the optional settings. Include the Docker pool in only the principal allowlists that need it. Paseo displays it as **Pod (+ Docker)**, marked privileged, and requires a user to select it. Its ID stays `docker`.

The sidecar runs privileged and shares the workspace's exact worktree mount path and PVC subdirectory, so Docker bind mounts reference the same files. It listens on a Unix socket shared with the main container. The controller sets `DOCKER_HOST` and keeps daemon-host Docker settings from overriding it. Set `docker.socketGroup` and the main container's supplemental groups for non-root access. Docker and containerd data live on a separate disk-backed `emptyDir`. Use `docker.sizeLimit` to bound that storage and `docker.resources` to set resource requests and limits.

Docker requires a cluster and namespace that allow privileged containers. Give access only to trusted daemons and workspaces. A privileged sidecar has broad node access. Docker images, containers and volumes in this workspace are discarded when the workspace pod is deleted.

Use a dedicated Docker backend and namespace with separate storage and pool grants. Keep ordinary namespaces on their existing Pod Security settings. On Kubernetes 1.34 or newer, enable the chart's validating policy for the dedicated guest namespace. Admission is off by default. The following snippet uses per-release Helm values. In the shared file, put `admission` under `controllers.docker.pool`.

```yaml
controller:
  pool:
    id: docker
    admission:
      enabled: true
      replicaSetControllerUsername: system:serviceaccount:kube-system:replicaset-controller
```

Set `image` for the controller, `controller.image` for the workspace, and `controller.pool.docker.image` for the sidecar to approved digest references. Configure a single Docker pool with the default workspace ServiceAccount and controller-managed volumes. `warmPoolCount` may be positive: warm Docker pods have the same shape as cold ones, and the policy lets the controller add a warm pod's `paseo.dev/assignment` label once, leaving the spec, annotations, owner references and every other label unchanged. Use workspace path components that start with an ASCII letter, digit, underscore or hyphen and contain only those characters and dots. The policy uses the resolved claim and path mappings, provider mounts and Docker parameters from that release. The namespace-scoped Deny binding denies other Pods there. The example shows the default ReplicaSet controller username. If your distribution uses a different API identity, confirm it with the cluster operator and set `replicaSetControllerUsername` explicitly.

The chart carries forward a legacy root `docker.admission` guard when its selector matches the sole pool ID. When rewriting the values, copy the guard settings to `controller.pool.admission` and remove the legacy block and its `pool` selector. Check that the same policy and Deny binding render before upgrading.

For a new guest, provision the Docker namespace and its storage first. Keep ordinary Pod Security in effect and leave Docker out of the Gateway principal grants. After installing the Gateway, install the Docker backend with the same `chart` variable from [Install controllers](setup.md#install-controllers).

```sh
scripts/helm-installation values.yaml docker upgrade --install docker "$chart" --wait
```

Allow the policy and Deny binding to take effect, then verify that an unapproved Pod is rejected by that binding and the controller Pod is accepted. Only then may the cluster operator set the dedicated guest namespace's privileged enforcement label. Run the full [launch preflight](#launch-preflight). Then add the Docker alias and backend principal mapping to the authorized Gateway principals and rerun the Gateway install command. Restrict workload and exec permissions in the guest namespace to the controller and trusted operators.

For migration, pause Docker launches and keep the existing guard active. Stage the chart policy and binding with the same approved digests, claims, mounts and settings as the current release. Verify that both guards are installed and that the new policy has no CEL warnings. Use a known-safe forbidden fixture to observe denial from the new binding and verify acceptance of the intended Pod. Retire the old guard only after the new guard is verified. If the old guard cannot admit the upgrade shape, restore ordinary Pod Security while switching guards and keep launches paused. Before removing a guard or uninstalling the Docker release, restore ordinary Pod Security or verify an equivalent replacement Deny binding is active. The chart retains the guard on Helm uninstall and requires confirmation for Argo CD prune or deletion. Remove retained admission resources after deactivation. In Argo CD stage these steps separately so reconciliation keeps the guard in place.

For vCluster deployments the host operator owns admission for translated Pods and verifies it independently. The [standalone guest admission example](../examples/docker-guest/README.md) remains available for manual installations. The Gateway and plugin still carry the explicit privilege flag when a backend sets `appendPrivilegedSuffix: false` to publish its configured pool label verbatim.

### Namespace and claim provisioning

The chart can manage a Namespace with `namespace.create: true` and `namespace.labels`. Use a single release to own each Namespace. The raw chart defaults to managing it, while the shared example uses `namespace.create: false` because the install steps use pre-provisioned namespaces. Keep `create: false` for a Namespace managed externally or by another Helm release. Omit the privileged enforcement label from chart-managed labels. Set it separately only after the Docker admission gate above.

Declare new claims in the release that uses them and keep referencing their names through the pool mappings, `controller.sessionStorage.claimName` or `gateway.stateClaimName`.

```yaml
persistentVolumeClaims:
  paseo-home:
    accessModes: [ReadWriteMany]
    size: 20Gi
    storageClassName: ""
    volumeName: paseo-home-guest-alias
```

If the claim should use dynamic provisioning, omit `volumeName` and use a suitable storage class. For static prebinding, the cluster operator provisions a PV for each claim. Set the claim's `volumeName` to that PV and the same `storageClassName` on both resources. Use an empty class on both sides for classless prebinding. Reserve the PV with a matching `claimRef.namespace` and `claimRef.name`, and verify capacity, access modes and volume mode agree. Use a `Retain` reclaim policy for an existing daemon export, and confirm that each vCluster storage alias points at the intended export. The chart places Helm's keep annotation on managed namespaces and claims. Configure corresponding retention in your GitOps controller before managing persistent resources with it.

### Gateway route storage

A normal Gateway install creates a retained RWX filesystem claim. In the shared
installation values, select an RWX-capable StorageClass in the Gateway namespace.
Set the equivalent fields under `gateway` when using per-release Helm values.
The storage provider must support overlapping mounts, atomic same-directory
rename, and file and directory fsync. Verify the provisioner in a disposable
namespace before use. For an existing compatible claim, set `stateClaimName`
and declare its `stateAccessMode` when rendering offline. Live Helm also checks
its actual access mode. Keep one owner for each claim. Use a new name for a
chart-managed claim and reserve `persistentVolumeClaims` for other claims.

```yaml
stateStorage:
  storageClassName: shared-filesystem
  size: 2Gi
```

The default claim name is `<release>-kubepools-gateway-state`. Set
`stateStorage.claimName` to choose another name. Helm keeps the claim on release
removal. Argo CD prompts for prune and deletion confirmation. Use a retained
backing volume and keep backups independently of the release.

#### Move an existing route claim during maintenance

1. Pause launches and execs and let the existing Gateway finish admitted work.
   Scale the Gateway to zero while it still references the old claim. For
   GitOps, sync and verify this as a separate step. If migrating a release
   older than the `replicas` setting, suspend reconciliation and scale its
   Deployment to zero directly. Wait for every Gateway Pod from every ReplicaSet
   to retire. In vCluster, also verify the matching host Pods are gone or fenced.
2. Apply the chart with the following shared values. Remove the old
   `stateClaimName` and `stateAccessMode` from the Gateway values. Choose a new
   claim name. Apply this stage without Helm `--wait`. The Gateway stays at zero
   replicas while the chart creates the claim.

   ```yaml
   replicas: 0
   stateStorage:
     claimName: gateway-state-rwx
     storageClassName: shared-filesystem
     size: 2Gi
   rollingUpdate:
     bootstrap: true
   ```

3. Create a temporary maintenance Pod in the Gateway namespace with the old
   claim mounted read-only and the new claim writable. For `WaitForFirstConsumer`
   classes, this Pod allows provisioning while the Gateway stays stopped. Wait
   for the new claim to be `Bound` and for both mounts to be available. Back up
   the old claim and copy its route JSON files into the root of the new claim,
   preserving names and contents. Compare the file list and SHA-256 sums on both mounts. Confirm the
   new files and directory are accessible to Gateway UID/GID 1000. Delete the
   copy Pod and wait for its mounts to detach. Keep the old claim and backup.
4. Verify the offline copy and that no legacy Gateway Pod is present. Apply
   `replicas: 1` and `rollingUpdate.bootstrap: false` while keeping the new
   `stateStorage` values. Check the Ready lease holder and an existing route
   before resuming launches. Apply and verify each stage separately in GitOps.

To reverse the storage move, pause and drain again, scale to zero, and back up
both claims. Copy the complete current route snapshot back to the original
claim while it has no Gateway writer. Check its checksum and ownership and
detach the copy Pod. Set `stateClaimName` to the original claim, remove
`stateStorage.claimName`, and declare the original `stateAccessMode`. Keep the
new claim and its backup. An RWOP claim requires the explicit maintenance path
or the pinned previous release. Complete
the same readiness and route checks before allowing launches.

### Launch preflight

Controller and Gateway probes report listener health. Authenticated
`GET /v1/gateway/pools` confirms routing and pool grants. Run the
following checks separately before enabling a pool for workspace launches.

1. As a cluster operator, inspect every existing claim referenced by the
   pool in the backend namespace. Verify the `Bound` phase, the expected
   volume and access mode, and that its backing directories match the daemon's
   worktree and Git roots. For example, one RWX claim can hold both mappings.

   ```yaml
   worktree:
     claimName: workspace-data
     basePath: /srv/paseo/worktrees
     subPath: worktrees
   repository:
     claimName: workspace-data
     basePath: /srv/paseo/repos
     subPath: repos
   ```

   ```sh
   kubectl -n "$BACKEND_NAMESPACE" get pvc workspace-data -o wide
   ```

2. Using an operator identity authorized to impersonate the controller
   ServiceAccount, check the existing chart permissions.

   ```sh
   CONTROLLER_ID="system:serviceaccount:${BACKEND_NAMESPACE}:${CONTROLLER_SERVICE_ACCOUNT}"
   for verb in get list create delete; do
     kubectl -n "$BACKEND_NAMESPACE" --as "$CONTROLLER_ID" auth can-i "$verb" pods
   done
   for verb in get create; do
     kubectl -n "$BACKEND_NAMESPACE" --as "$CONTROLLER_ID" auth can-i "$verb" pods --subresource=exec
   done
   ```

3. Prepare a manifest matching the release's generated Pod, including its
   identity labels, owner reference, image digests, volumes and workspace
   paths. Use an unused workspace name. Include the Git mount in the main
   container for a linked worktree. For Docker, prepare a second manifest
   with a disallowed claim or image. The intended request must be accepted
   and the changed request must be rejected by admission.

   ```sh
   kubectl -n "$BACKEND_NAMESPACE" --as "$CONTROLLER_ID" create --dry-run=server -f intended-pod.yaml
   kubectl -n "$BACKEND_NAMESPACE" --as "$CONTROLLER_ID" create --dry-run=server -f denied-pod.yaml
   ```

4. Ask the host operator to repeat admission verification for the translated
   Pod when a virtual cluster syncs it to a host cluster. Server-side dry-run
   checks authorization and admission. Claim inspection and storage
   verification cover separate dependencies. Runtime startup also depends
   on scheduling, image pulls, and successful mounts.

Operators use their own credentials for claim inspection and impersonation.
The chart's existing permissions cover the controller's lifecycle operations.
Paseo displays the controller's permission or Pod rejection guidance during
launch. Administrators can use their cluster's audit records for exact
policy and identity details.

## Helm and GitOps configuration

When the Gateway bootstraps the issuer, it needs access to cert-manager's cluster resource namespace. This defaults to `cert-manager`. To override it, set `internalTLS.clusterResourceNamespace` in the shared file or `gateway.internalTLS.clusterResourceNamespace` in per-release values.

The helper passes the selected `namespace.name` to Helm. A matching `-n` or `--namespace` is accepted. A conflicting namespace stops the command. Use the controller key as the Helm release name when relying on the generated Service URL.

The helper derives `gateway.backends` from `controllers`. In a shared controller entry, set `url` if the release name differs from the controller key or the backend uses another HTTPS origin. Set `alias` if the public execution ID differs from the controller key. The helper uses `pool.id` for the controller grant and derives the route privilege from `pool.docker.enabled`. Helm can render the Gateway before its controllers are running, provided at least one controller is configured.

For a source build, use `charts/paseo-kubepools` as the chart and set the per-release root `image` to your controller build.

For GitOps or direct Helm rendering, run `scripts/helm-installation values.yaml <component>` to emit the per-release values and use that component's namespace as the release destination. Raw Helm and GitOps take the actual namespace from the release destination. The helper places Gateway settings under `gateway` and backend settings under `controller`. For a direct Gateway install, set or override `gateway.backends` with the same controller origins, IDs and trust settings. A shared controller's `image` maps to `controller.image` for the workspace. Its `deploymentImage` maps to the per-release root `image` for the controller Deployment and its MCP relay. Use `namespace.create` and `namespace.labels` on the release that owns each namespace.

### Pool-wide settings and pools

Settings every workspace shares go once in the root `poolDefaults` block of the shared installation values. `scripts/helm-installation` passes it to every backend as `controller.poolDefaults`. Each `controllers.<id>.pool` then holds only what makes that backend different:

```yaml
poolDefaults:
  mcpRelay: {upstreamURL: https://paseo-mcp.example.internal/mcp/agents, caSecretName: paseo-mcp-ca}
  worktree: {claimName: paseo-worktrees, basePath: /srv/paseo/worktrees}
  repository: {claimName: paseo-repositories, basePath: /srv/paseo/repos}
  container:
    securityContext: {runAsNonRoot: true, runAsUser: 1000, runAsGroup: 1000}
controllers:
  standard:
    image: ghcr.io/your-org/paseo-workspace:stable
    pool: {id: standard, label: Pod, description: A plain workspace pod}
  docker:
    image: ghcr.io/your-org/paseo-workspace-with-docker-cli:stable
    pool:
      id: docker
      label: "Pod (+ Docker)"
      description: A workspace pod with its own Docker daemon
      docker: {enabled: true, image: docker:28.5.2-dind, socketGroup: 1000}
      podSpec: {securityContext: {supplementalGroups: [1000]}}
```

`poolDefaults` accepts `mcpRelay`, `worktree`, `repository`, `sharedHome`, `optionalMounts`, `sidecars`, `container`, `podSpec`, `idleMinutes`, `warmPoolCount` and `poolChange`. Session storage stays per backend in `controllers.<id>.sessionStorage`, because each backend namespace has its own claim.

A pool may set only:
- `id`, `label`, `description` (one line of up to 200 characters, shown under the pool in **Execution**), `image` and `admission`;
- `docker` and `appendPrivilegedSuffix`;
- `container.resources`;
- `podSpec.nodeSelector`, `tolerations`, `affinity`, `topologySpreadConstraints`, `priorityClassName`, `runtimeClassName`, `imagePullSecrets` and `securityContext.supplementalGroups`;
- `warmPoolCount` and `idleMinutes`;
- extra `optionalMounts`, and extra `sidecars` without `volumeMounts`, `volumeDevices` or `securityContext`. The chart runs a pool's sidecars as non-root, so they can't reach workspace files. Define a sidecar that needs mounts or a security context in the shared block.

Any other key fails the render with a message that names it. Mounts, the MCP relay, session persistence and security contexts therefore come from the shared block alone, and no pool can weaken them.

A Docker backend with [guest admission](#optional-docker-pool-for-trusted-workspaces) accepts no sidecars, optional mounts or extra main-container mounts, and only the `serviceAccountName` (`default`), `imagePullSecrets`, `securityContext`, `nodeSelector`, `affinity`, `tolerations` and `topologySpreadConstraints` pod fields. The shared block applies to it too, so keep sidecars, optional mounts and other pod fields such as `runtimeClassName` or `priorityClassName` out of `poolDefaults` and set them in the pools of the backends that use them.

The chart merges the two into one pool:
1. Maps merge key by key, and the pool's value wins where it may set one.
2. Lists replace the shared list whole, for example a pool's `imagePullSecrets` or `tolerations`.
3. Scalars replace the shared value, including `0` (`warmPoolCount: 0` turns warm pods off for that backend). A `null` is an error: a pool can't unset a shared setting.
4. `optionalMounts` (by mount name) and `sidecars` (by container name) are unioned. A name defined in both is an error, so a pool can add mounts and sidecars but never replace shared ones.

The merged pool goes through the same validation as before, and the controller config, the admission policies and the pods are exactly what the same settings in the former layout produced. CI renders an installation in both layouts and requires identical manifests, so moving to the shared layout changes no pod and replaces no warm pod.

**Migrate.** The former layout, with every setting repeated in each pool, still works in this release:
1. Move `worktree`, `repository`, `sharedHome`, `container.securityContext`, `idleMinutes` and the other shared settings from every pool into the root `poolDefaults` block, and the root `mcpRelay` into `poolDefaults.mcpRelay`.
2. Keep per-backend differences in each pool.
3. Render each backend before and after and compare. The output should be identical.

While a file has no root `poolDefaults` block, `scripts/helm-installation` warns on stderr that the legacy layout is accepted in this release only. It also warns when backends differ in a setting that becomes pool-wide (`worktree`, `repository`, `sharedHome`, `container` apart from `resources`, and `podSpec` apart from the fields a pool may set), such as a shared home one backend lacks. `helm install` and `helm upgrade` repeat these warnings in the release notes. `helm template` and GitOps tools don't show release notes, so check the helper's stderr there.

#### Migrate existing Helm values

Preserve the owner of each Namespace before upgrading. For existing releases that use an externally managed Namespace, set `namespace.create: false` explicitly in raw Helm or GitOps values. The helper supplies the former `false` default when a legacy `releases` entry omits it. If the release already owns its Namespace, keep `namespace.create: true` and retain its labels. Render using the existing release name and namespace, and compare the Namespace manifests before upgrading.

For a legacy bootstrapped issuer, keep the existing `internalTLS.issuerName` and issuer namespace. Raw Helm still accepts root `internalTLS.bootstrap` and `internalTLS.clusterResourceNamespace` and uses those legacy values when present. When rewriting per-release values, move both keys to `gateway.internalTLS` and remove the old keys. Check that the same Issuer, root Certificate and ClusterIssuer render before upgrading.

The helper still reads legacy `shared` and `releases` files. The chart accepts a single-entry `controller.pools` or root `pools` map. To migrate, keep the former map key as `controller.pool.id`, move the image reference verbatim to `controller.image`, and copy the remaining pool fields into `controller.pool`. Keep controller principal names and their pool grants. The legacy pool's image takes precedence while the old field exists, preserving explicit references including Docker digests.

Legacy `gateway.pools` routes still render when each backend serves one controller pool. To migrate a route in per-release values, keep its backend key and move the public ID into that backend's `alias` when it differs from the key. Set the backend's `pool` to the controller ID when it differs from the public alias, and carry forward `privileged: true` for Docker. Remove the legacy map after rewriting all routes. Keep the Gateway state claim, URLs, public aliases, token digests and backend principal mappings stable. If a legacy backend serves several aliases for the same controller pool, keep the legacy route map to retain those aliases.

If a legacy backend has multiple controller pools, the chart requires a split. Inventory routes, grants and saved assignments, then drain workspaces before moving their routes to separate backend releases. Preserve the existing release, backend key and URL for the pool that stays there. Provision separate releases and explicitly migrate each moved route and its grants. Compare the rendered Gateway and controller configurations with the inventory before cutover. When switching from legacy keys to the new ones, upgrade with a complete values file and `--reset-values` so Helm does not merge old routing or admission settings back in.

For image pulls, set `imagePullSecrets` for chart deployments and `poolDefaults.podSpec.imagePullSecrets` for workspaces (or a pool's `podSpec.imagePullSecrets`, which replaces the shared list). Each entry references an existing registry Secret by `name` in the namespace where the Pod runs. Use your secret manager to provision credentials and distribute only the Secret names in values.

The Gateway uses a dedicated internal client certificate. Controllers verify its CA and configured DNS SAN before accepting the asserted backend principal, and the Gateway verifies the CA and hostname of each controller. Cert-manager issues 24-hour serving and client certificates, renews them with eight hours remaining and rotates their keys. The Gateway reads new client material on each connection, and the servers reload mounted TLS material for new connections. The bootstrapped root is renewed with the same trust key. For a root key rollover, use operator-managed overlapping CA bundles and renew leaves under the replacement issuer before removing the old CA.

With externally managed PKI, supply the Gateway client Secret through `gateway.credentialsSecretName` with `tls.crt`, `tls.key` and backend trust `ca.crt`. Set `controllers.<id>.caFile` in shared values or `gateway.backends.<id>.caFile` in direct Helm values when a backend needs a different CA key. For each controller, provide a serving `controller.tlsSecretName` and a `controller.gatewayClientCASecretName` containing the client CA at `ca.crt`. The Gateway serving Secret is separate and may use a publicly trusted certificate such as Let's Encrypt. Backend servers and client certificates use private trust.

From the daemon network verify Gateway HTTPS and authenticated HTTP/2 pool discovery. Expect HTTP 200 and each alias granted to that daemon. Use `--cacert` with a private Gateway serving CA.

```sh
curl --fail --http2 --write-out '\nHTTP/%{http_version}\n' \
  --header @gateway-auth-header.txt \
  https://gateway.example.internal/v1/gateway/profiles
```

Create `gateway-auth-header.txt` with mode 0600 and the line `Authorization: Bearer <gateway token>`. Remove it after verification. A Standard-only credential should see only `standard`; a dual-pool credential should see `standard` and `docker`. Rotate a Paseo token with a Gateway values update and replacement daemon token file at the same path. Keep Gateway and backend principal names to retain ownership.

### Paseo MCP tools in workspaces

Every workspace, on every backend and for every pool, reaches Paseo's MCP tools through a relay sidecar. This covers the Paseo MCP tools and plugin tools such as `github_*`. The relay is required: a backend without it doesn't render, and the controller refuses to start.

Configure a private HTTPS route to the password-protected daemon's agent MCP endpoint. The HTTPS hostname must match the certificate, and the frontend must forward `/mcp/agents`, the query string and the Authorization header to Paseo. If the frontend preserves its public-facing Host header, allow that hostname in Paseo's HTTP host configuration. Limit network access to the intended daemon and private frontend. Workspace workloads hold the daemon's existing shared MCP capability and caller semantics, so use trusted workloads only.

In each backend namespace, create a Secret with the upstream trust bundle in `ca.crt`. Then set the relay once, in the root `poolDefaults` block of the shared installation values. It applies to every backend:

```yaml
poolDefaults:
  mcpRelay:
    upstreamURL: https://paseo-mcp.example.internal/mcp/agents
    caSecretName: paseo-mcp-ca
```

With direct Helm values, set the same block under `controller.poolDefaults.mcpRelay`. A pool can't set or disable it. The chart can't derive the upstream itself, because the daemon's private route isn't part of the Gateway values.

The relay uses the controller image and listens at `127.0.0.1:6767` inside each workspace and warm pod. It accepts only `/mcp/agents` and streams MCP requests and responses. Paseo still authenticates requests and uses the caller ID supplied by its existing provider configuration, so the relay needs no new token or provider configuration. A pod becomes Ready when a probe through the relay reaches the verified upstream and gets Paseo's expected HTTP 401 for an unauthenticated request.

**Upgrade.** v0.8.7 and earlier allowed a backend without a relay and a per-pool opt-out:

1. Add `poolDefaults.mcpRelay` and create the CA Secret in every backend namespace, including Docker backends that had no relay. For one release, the former root `mcpRelay` and `controller.mcpRelay` still work with a warning, and they must match `poolDefaults.mcpRelay` when both are set.
2. Remove `mcpRelayEnabled` from every pool. `true` is still accepted for this release with a warning. `false` fails the render.
3. In a Docker guest, render the new Deny policy with the digest-pinned controller, workspace and Docker images. Then follow the [guard migration procedure](#optional-docker-pool-for-trusted-workspaces) for the new pod shape before resuming launches. A host-side guard must admit the relay sidecar on every workspace pod.
4. Stop the workspaces created before the upgrade, so that they get the relay.

Test Ready status and a Paseo tool call in a fresh Claude and Codex agent on every backend.

### Optional pool mounts

In **KubePools → Pools → Mounts**, expand a pool to inspect the controller's mount configuration. Worktree and linked Git entries show the configured base paths. Installation mounts are required.

To allow edits, define exact entries in `controllers.<id>.pool.optionalMounts` and grant `mountEditors: [<backend-pool-id>]` to the corresponding backend principal. See the [installation values example](../config/installation-values.example.yaml). Each entry names a dedicated PVC, a nonempty relative subpath and a destination below `/home/paseo/mounts`. Access defaults to `ro`. Set `access: rw` to authorize writes. Docker pools support mount inspection.

Provision the PVC and its approved paths before enabling the option. Keep the claim limited to approved data, and keep subpath parent directories under administrator control. Reserve `allowSensitive: true` for explicitly approved credential or hidden paths. Kubernetes resolves subpaths inside the PVC.

Selections persist per backend principal and pool in a dedicated controller ConfigMap. Keep the ConfigMap across controller upgrades. A change replaces unclaimed warm pods for that pool and principal. Assigned pods use their current mounts until recreation.

### Workspace session persistence

Every backend requires session storage. It keeps Claude Code's `projects` directory and Codex's `sessions` and `archived_sessions` directories for each workspace, so an agent resumes the same session ID after its pod is replaced. The harness keeps its effective config directory and continues to use the existing settings and credential mounts. Codex rebuilds its lookup state from rollout files when it resumes by ID. Codex databases, Claude file-history checkpoints and other harness files stay on their existing storage.

```yaml
controllers:
  standard:
    sessionStorage:
      claimName: paseo-workspace-sessions
      gid: 1000                               # default
      claudeConfigDir: /home/paseo/.claude    # default
      codexConfigDir: /home/paseo/.codex      # default
    pool:
      container:
        securityContext:
          runAsNonRoot: true
          runAsUser: 1000
          runAsGroup: 1000
```

Set each config directory to the absolute in-pod path the harness resolves. Claude uses `CLAUDE_CONFIG_DIR` or `$HOME/.claude`. Codex uses `CODEX_HOME` or `$HOME/.codex`. If you use a custom path, set the matching environment override on the workspace image or pool. The image must give the workspace UID a writable config directory and provide `ln -sT` and `readlink`. Create these directories in the image before mounting individual provider files, so that the container runtime keeps the parent directories' ownership. The launcher leaves pre-existing session directories in place and reports a conflict, so migrate session data before you use an image that prepopulates those paths. Every command in the workspace, including terminals and Git, starts through this check. A mismatch therefore blocks the whole workspace, not only the agent, until the image or environment is fixed. All pools that share a backend must run the workspace as the same UID, so that a workspace keeps write access to its history when it moves between pools.

Provision a separate retained PVC for each backend. The filesystem must support writable Kubernetes subPath mounts, atomic same-filesystem rename and directory fsync. Use ReadWriteMany when the controller and workspace pods can run on different nodes. ReadWriteOnce is suitable only when the storage topology keeps both controller Pods and all of their workspace Pods on the same node. Before switching session claims, retire the workspace writers using the old claim while the old controller can finalize their sessions. Pause launches and fully stop the controller before copying or mounting its replacement claim. Create its `data/` directory as described below. The chart runs the controller with that UID and GID. Set the workspace's effective GID to the same GID, and leave pod-level `fsGroup` unset. On a network filesystem, check that nodes can mount private subdirectories and that workloads cannot connect directly to the storage export. Verify this from both Standard and Docker workloads before rollout. The controller refuses to start without the mount or when its directory-sync check fails.

Some NFS servers reject fsync on directories. Longhorn RWX volumes, for example, return `EREMOTEIO`. If the claim is a hard NFS mount of an export you have verified uses `sync`, set `sessionStorage.nfsSyncExport: true`. A server exporting with `sync` commits creates, renames and removals to stable storage before it replies, so the controller then skips directory fsync. The controller still refuses to start if the acknowledged storage is not mounted as NFS, or is mounted `soft` or `softerr`. Do not set it for an `async` export. Without it, the controller keeps requiring directory fsync and refuses to start when that fails. Workloads must not be able to reach the NFS server directly. Block workspace egress to it, for example port 2049, with a NetworkPolicy.

All session state lives in the claim's `data/` directory. The claim root's owner and mode don't matter: some RWX provisioners reset them, for example Longhorn's share-manager sets the export root to `0777` every time the share starts.

The chart creates `data/` with a session bootstrap Job. Helm runs it on first install. For a maintenance bootstrap, set `controller.rollingUpdate.bootstrap: true` in the backend values. This enables Helm's `pre-upgrade` hook and Argo CD's `PreSync` hook. Routine rolling upgrades reuse the prepared directory and skip the Job. For a fresh GitOps install, prepare the directory before the first normal sync.

The Job runs as UID `10001` and the session GID, with every capability dropped. It creates `data/` if it is missing, sets mode `2700`, and fails if `data/` ends up with any other owner, group or mode. The claim root must be writable by UID `10001`. Longhorn and NFS roots set to `0777`, and earlier Paseo roots owned by `10001`, already are. On a fresh block-storage volume with a root-owned `0755` directory, the Job stops and prints the root's owner and mode. Prepare such a root once on the storage server or with a one-off root pod before the first install, while the session-claim policy is absent. Create `data/` as `10001:<gid>` with mode `2700`, or give UID `10001` write access to the root.

**First Go upgrade or maintenance rollback.** Pause launches and automated sync. Retire the existing workspace writers, then stop and fence the controllers and Gateway. In vCluster, verify that the corresponding host pods have also stopped. Apply and verify admission for the exact target image, bootstrap command and workload shapes before starting a hook. Stage host policies and their Deny bindings first where applicable, then guest policies and bindings. During rollback, use the same order with the previous release as the target and verify its legacy bootstrap command. Follow the [first Go upgrade admission procedure](go-port.md#admission-during-the-first-go-upgrade) and the [maintenance rollback procedure](controller-lease-leadership.md#maintenance-rollback-to-v0819).

Argo CD skips hooks during a selective sync. When the target requires a bootstrap Job and you're syncing selectively, apply and verify the target policies first. Then run the Job from the target chart and values, wait for it to complete, and sync the controller workloads:

```sh
helm template <release> <chart> -n <namespace> -f values.yaml --show-only templates/session-bootstrap.yaml |
  kubectl -n <namespace> apply -f -
kubectl -n <namespace> wait --for=condition=complete --timeout=5m job/<release>-pool-controller-session-bootstrap
kubectl -n <namespace> delete job <release>-pool-controller-session-bootstrap
```

The controller mounts only `data/`, at `/sessions`, and refuses to start if it is missing or has a different owner or mode. If `data/` is missing, kubelet creates it as root and the controller fails closed. Each pod's `main` container mounts only `data/slots/<pod>`.

**Session-claim admission.** Every backend installs a ValidatingAdmissionPolicy and binding for its namespace, named `paseo-session-claim-<hash>`. Installing a backend therefore needs permission to create cluster-scoped admission policies. The policy applies to any pod that references the session claim, under any volume name, and admits only three shapes:

- workspace pods created by the controller's ServiceAccount, named `workspace-<32 lowercase hex>`, carrying the session finalizer, where only `main` mounts the claim, once, at `/var/run/paseo-sessions` with subPath `data/slots/<own name>`, and runs as the workspace UID and GID;
- the controller's pods, created by the ReplicaSet controller for the controller's ReplicaSet. They must use the controller image's repository, the image's own entrypoint, the controller's environment, configuration ConfigMap and volumes, and the controller ServiceAccount. They run as UID `10001` with no capabilities and no host namespaces, with `/sessions` mounted from subPath `data`;
- the bootstrap Job's pod, created by the Job controller for the chart's Job. It runs `/paseo-session-bootstrap <gid>` from the controller image's repository, as UID `10001` and the session GID, with no capabilities and the claim root at `/claim`.

The chart's session-claim policy trusts the controller image repository, and the bootstrap executable ships inside that image. Treat anyone who can push to that repository as trusted with the session data. A repository match alone does not admit a different command or Pod shape. The policy from a Node.js release checks for the legacy shell command, so the v0.9.0 bootstrap Pod requires the target policy before it starts. Separately managed policies may also pin exact image digests.

Any other pod that references the claim is denied, whether it comes from a workload controller, Argo CD, a Job or a person. Ephemeral containers are always denied on such pods, so `kubectl debug` cannot reach the claim through a workspace pod's volume. Updates must leave the pod spec unchanged. Metadata changes such as finalizer removal stay allowed. If your cluster doesn't use per-controller ServiceAccount credentials, set `controller.pool.admission.replicaSetControllerUsername` and `jobControllerUsername` to the usernames shown in the API server audit log. On Docker backends with guest admission, include the Docker guard in the target policy stage. Its Job rule must also admit the target bootstrap Pod:

```sh
helm template <release> <chart> -n <namespace> -f values.yaml --show-only templates/docker-admission.yaml | kubectl apply -f -
```

On workspace pods, the Docker guard freezes every `paseo.dev/*` annotation and label and the `app.kubernetes.io/managed-by` and `app.kubernetes.io/instance` labels, in both directions. The only exception is the one-time `paseo.dev/assignment` label, which the controller adds when it claims a warm pod. Other annotations and labels may change, so metadata that vCluster or a CNI add after creation, such as Multus network status, is accepted. Select workspace pods in NetworkPolicies and Services only by these frozen labels, `paseo.dev/*` and `app.kubernetes.io/managed-by` or `instance`. Anyone who can patch pods could add other labels to a workspace pod and move it into a more permissive policy.

**Trust boundary.** The policy checks pod shapes, not every route to the data. Treat these as access to all session data on the backend, and grant them only to trusted operators:

- creating pods or workloads in the backend namespace, because such a pod can use the controller's ServiceAccount;
- `pods/exec` into the controller pod.

Use RBAC and Pod Security to block the routes the policy doesn't see:

- PersistentVolumeClaims whose `dataSource` is the session claim, such as a CSI clone. Generic ephemeral volumes that clone the claim are denied by the policy, because the Kubernetes controller manager, not the pod's author, creates their PVC;
- VolumeSnapshots of the session claim;
- inline `nfs` or `hostPath` volumes that point at the storage. Pod Security `restricted` blocks these.

Anyone who can bypass admission, such as a cluster administrator, can still mount the claim root and rename or replace `data/`, because the root has no sticky bit. The controller's mount stays bound to the original directory. New pods resolve `data/slots/<pod>` by path, though, so a replaced `data/` fails closed: the slot is missing or owned by root, and every command exits 126.

**Upgrade from v0.7.0 or v0.8.0.** Those versions keep `workspaces/`, `slots/` and `bindings/` in the claim root. The bootstrap Job moves them into `data/` with atomic renames, but only once the root's `slots/` and `bindings/` are empty, which means the backend is drained. Otherwise it fails the upgrade and asks you to drain. It never deletes anything, and it stops rather than nesting old state inside an existing `data/<dir>`. Before upgrading, while the old controller is still running, pause launches, set `warmPoolCount: 0` and stop every workspace on the backend. A workspace launched during the upgrade could leave part of its state in the old layout. Wait until no workspace pod remains, so that the controller can clear each pod's finalizer. Then upgrade, and restore `warmPoolCount`.

`data/` holds three directories, all owned by the controller:

- `workspaces/<workspace>`: a workspace's session state while no pod holds it
- `slots/<pod>`: one empty, pod-private directory created just before each pod
- `bindings/<workspace>`: a durable record of the pod that currently holds the workspace

Warm and cold pods follow the same path. Each pod's `main` container mounts only `data/slots/<pod>` at `/var/run/paseo-sessions`. Sidecars, the Docker daemon and other pods have no such mount. When a workspace is bound to a pod, the controller first records the binding. That happens after claim for a warm pod and after creation for a cold pod. The controller then moves the workspace directory into the slot and allows commands only after that. The workspace ID is the storage key, independent of the checkout path or prepared worktree. **KubePools → Pools → Mounts** lists the slot and the harness directories it links as required, locked mounts.

Stop, idle cleanup, eviction, replacement and archive all keep the data. The controller never deletes session state. Each pod carries the `paseo.dev/session-writer` finalizer. When a bound pod is deleted, the controller waits for Kubernetes to report that the main container has terminated. Only then does it move the state back to `workspaces/`, clear the binding and remove the finalizer. A replacement pod cannot bind the workspace while the binding names another pod. A node partition or loss, or a grace-0 force delete, can leave termination unconfirmed. The controller then reports the pod as stuck after 10 minutes and keeps the finalizer. Follow [Recover a workspace stuck in Terminating](#recover-a-workspace-stuck-in-terminating). If someone removes the finalizer by hand anyway and the pod disappears, the controller keeps its binding and blocks the workspace. In that case, pause the controller, move the retained workspace directory from its slot back to `data/workspaces/`, clear the binding in `data/bindings/`, and resume. Before replacing the session PVC or uninstalling a backend, drain its workspaces and warm pods while the controller is running, so that it can clear their finalizers.

To upgrade, add `controllers.<id>.sessionStorage` to shared installation values, or `controller.sessionStorage` to direct Helm values. Helm rejects a backend without a claim reference. Pods created before the upgrade have no slot. Paseo asks you to stop and relaunch them, and their earlier conversations are not carried over automatically. To keep a conversation, export it from the old pod before stopping it. Then use the controller's stable workspace pod name, or the `paseo.dev/assignment` label of a claimed warm pod, as the key under `data/workspaces/` on the new claim. Import only that workspace's files into `claude/projects`, `codex/sessions` or `codex/archived_sessions` below that key, and preserve filenames, Claude project directory names and Codex dated paths. Give the workspace and harness parent directories UID 10001, the workspace GID and mode 2710, and give the harness data directories the same ownership with mode 2770. Keep the original ownership of their contents. Keep the originals until a same-ID resume succeeds, and keep the backend release name and principal stable so that the controller resolves the same key.

For Docker backends, render the updated generated admission policy with the pinned images, and update any host-side guard for the translated pod shape. Check that the policy allows only `data/slots/<pod name>` on the main container, pins the controller's own mount to `data`, requires the finalizer, and denies the session volume in the Docker sidecar.

This covers native Claude Code session resume and Codex app-server thread resume. Paseo's daemon-local Claude transcript import, replay and rewind still need a workspace-scoped read integration to see files kept only on the backend. Other harnesses need their own storage mapping and a same-session replacement test before they are added.

#### Session fencing in a vCluster

When the controller runs inside a vCluster, it only sees the guest pod. The vCluster pod syncer (checked against v0.37.6) removes finalizers when it translates the guest pod for the host. As a result, `paseo.dev/session-writer` exists only on the guest pod, and the guards must be split:

- The guest guard requires the finalizer at CREATE and leaves finalizers editable on UPDATE.
- The host guard enforces the session claim, the `data/slots/<pod name>` subPath on `main` only, and main's UID and GID.

The controller releases a slot only when the guest pod's `main` status reports `terminated` with a container ID, and never from the phase alone. In a vCluster, that guest status is what the syncer last copied from the host pod. Fencing depends on two syncer behaviours, which test cluster must re-verify on every vCluster upgrade:

- **No new host pod is created for a guest pod that has already started.** If the host pod disappears and the guest pod is terminating or has a start time, the syncer deletes the guest pod instead of syncing it again. The finalizer then keeps the guest pod `Terminating`. A harness only runs after the guest pod is Ready, so a guest pod that holds session state always has a start time.
- **Container status comes only from the host.** If the host pod is force-deleted, or the node is lost and PodGC removes the host pod, the guest pod keeps the last status the syncer copied. That status shows `main` running, so the slot stays bound and replacement stays blocked.

A v0.8.2 test recorded 20 of 20 normal stops completed in 16 to 33 seconds, none stuck. A grace-0 force delete of the guest pod does get stuck. The host pod disappears, the guest status stays at `main` running, and the finalizer is never released. A lost node would most likely do the same. Recover such pods with the procedure below.

### Recover a workspace stuck in Terminating

The controller never releases a session writer it can't confirm stopped. A workspace pod that has been Terminating for more than 10 minutes while still holding the `paseo.dev/session-writer` finalizer is reported in three places:

- the controller log, on every sweep, with the pod, its UID, the workspace and the elapsed time;
- a `SessionWriterUnconfirmed` Warning Event on the pod, at most once an hour (`kubectl describe pod <pod>`);
- the workspace status in **KubePools → Workspaces**, shown as "Stuck stopping, ask an administrator".

The workspace can't run again until an administrator confirms that the old writer is gone. Grace-0 force deletes and lost nodes cause this. Normal stops don't.

1. **Identify the pod.** Note its name, UID and workspace:

   ```sh
   kubectl -n <namespace> get pod <pod> -o jsonpath='{.metadata.uid} {.metadata.labels.paseo\.dev/assignment} {.spec.nodeName}{"\n"}'
   ```

   A cold pod's workspace is its own name.

2. **Prove that no writer remains.** Every check must pass before you continue.
   - The pod's node is Ready, or has been fenced: powered off, or deleted after its machine was confirmed gone.
   - On that node, the container runtime has no workspace and no container, including stopped ones, for the pod. Without a vCluster, filter by the pod's UID:

     ```sh
     crictl pods --label io.kubernetes.pod.uid=<uid> -q
     crictl ps -a --label io.kubernetes.pod.uid=<uid> -q
     ```

     Both must print nothing. From the API, `kubectl get --raw /api/v1/nodes/<node>/proxy/runningpods/` must not list the UID either.
   - In a vCluster, the host pod has a different UID, which is gone once the host pod is. vCluster names host pods `<guest pod>-x-<guest namespace>-x-<vcluster>`, and keeps the prefix `<guest pod>-x-` even when it shortens a long name. Check on the host node by that prefix, which also matches stopped containers:

     ```sh
     crictl pods --name '^<guest pod>-x-' -q
     crictl ps -a -o json | jq -r '.containers[] | select(.labels["io.kubernetes.pod.name"] | startswith("<guest pod>-x-")) | .id'
     ```

     Both must print nothing. In vCluster's multi-namespace mode, host pods keep the guest pod's name, so match `^<guest pod>$` and the exact name instead of the prefix. Also check that no pod in the host namespace has the `vcluster.loft.sh/object-uid` annotation set to the guest UID.

3. **Preview the release.** The command runs inside the controller pod and changes nothing with `--dry-run`:

   ```sh
   kubectl -n <namespace> exec deploy/<controller> -- /paseo-retire-fenced --pod <pod> --uid <uid> --dry-run
   ```

   It refuses a different UID, a pod of another controller, a pod that isn't stuck yet, and a pod the controller can release on its own.

4. **Release it.**

   ```sh
   kubectl -n <namespace> exec deploy/<controller> -- /paseo-retire-fenced --pod <pod> --uid <uid> --confirm-writer-stopped
   ```

   The command does what a normal stop does. It moves `data/slots/<pod>/<workspace>` back to `data/workspaces/<workspace>` and removes the binding and the empty slot. It stops instead of overwriting an existing `data/workspaces/<workspace>`. Then it releases the finalizer, with UID and resource version preconditions. It never deletes session data. The pod disappears within seconds.

5. **Continue or archive.** The workspace's next launch resumes the same Claude and Codex sessions on a new pod. You can also archive the workspace in Paseo as usual.

If the command fails before its `storage-retired` step, nothing has changed. If it fails after that step, for example because the pod changed, the session state is already back in `data/workspaces/` and the binding is gone, but the finalizer is still held. That state is safe: the workspace can't start a new pod while the old one is Terminating. Run the command again after fixing the cause; every step is safe to repeat. Don't remove the finalizer by hand, because the controller then keeps the workspace's binding and blocks the workspace.

### Lifecycle

The controller scans assigned workspace pods once a minute. By default, a pod becomes eligible for deletion after 120 idle minutes. Launches, command completion and controller restarts reset the clock. Active commands and open terminals keep the pod alive.

To retain assigned pods through idle periods, set `controllers.<id>.disableIdleEviction: true` in shared installation values or `controller.disableIdleEviction: true` in a direct backend release. The switch overrides that controller’s pool timers. Omit it or set it to `false` to use each pool’s `idleMinutes` again. The controller still handles explicit Stop, archive and Park, failed pods, release replacements and warm standby reconciliation. Deleting the controller Service garbage-collects its workspace pods.

A pool can also set `idleMinutes: 0` at installation. Changing that field later changes the pool revision. The controller switch keeps the pool definition intact. When upgrading with parked workspaces, keep their launch inputs stable, including the relay image and workspace Pod revision. The chart normally derives both from the release. Verify Requeue compatibility before rollout.

Set `controllers.<id>.clusterDisplayName` in shared values or `gateway.backends.<id>.clusterDisplayName` in per-release values to show that backend’s cluster in the Execution picker. Backends in the same cluster can share a name. The picker shows “Runs on a Kubernetes cluster” if the Gateway does not supply a name.

### Existing workspaces

Choose a pool in **New workspace → Execution** when creating the workspace. **KubePools → Workspaces** shows assigned workspaces even before a pod starts or after it stops. **Refresh status** shows the pod state. To change pools, stop the workspace and wait for **No running workspace**. A stop ends running sessions and discards ephemeral state. Shared files remain on the volume. Reopen agents and terminals to use the new route.

Assigned workspace launches require the saved Gateway and its pool grant. To require a pool on new workspace launches, enable **Require a pool** in the Gateway tab.

### Upgrade from direct connections

First complete the [assignment and naming checks](naming.md). This procedure assumes canonical names and configuration.

1. Keep both backend release names, namespaces, Services, storage and existing principal names. Back up the existing plugin configuration and inventory its workspace-to-pool assignments. Configure exact aliases and privilege for those assignments in Gateway. The Standard and Docker aliases are `standard` and `docker`.
2. Keep the current plugin installed while staging the new Gateway and backends. For a short overlap, set `controller.allowDirectMigration: true` and keep the old `tokenSha256` grants alongside the Gateway identities. Keep the old serving certificate trusted by the old plugin for this step. To keep an externally managed serving certificate, set `controller.tlsSecretName` to the verified Secret, mount its serving CA with `gateway.backendTrustSecretName` and set `gateway.backends.<id>.caFile: /backend-trust/<key>`. The managed path can issue backend client trust material while the existing controller serving Secret remains in use. You can also drain first using the old releases, then deploy the new backend serving certificates and Gateway together during the maintenance window.
3. Verify both scoped pools through the Gateway from the daemon network and confirm HTTP/2. Pause new workspace launches and stop old workspaces with the old plugin. Wait for them to disappear before changing routes. Existing sessions must be reopened after the cutover. Shared worktree data remains available.
4. Upgrade the existing plugin installation in place so it can read its existing host settings. Keep the staged direct routes available for rollback during the cutover window. Go to **Gateway → Migrate to Gateway**, enter the verified Gateway URL and token paths, then select **Migrate saved assignments**. The operation keeps every workspace ID and pool alias, and checks each assigned pool's privilege and grant before saving. Pending assignments still need a pool before launch. If the migration fails, fix the Gateway grants or aliases and retry with the settings still intact.
5. Check **Workspaces** and **Pools** after saving to verify that the assignments and scopes match the inventory. Once all migrated daemons use the Gateway and any remaining direct streams have drained, remove direct routes and legacy token digests, and turn off `controller.allowDirectMigration`. Verify the Gateway still returns the expected pools. A rollback to direct connections requires restoring both the previous plugin version and backed-up host settings and infrastructure as a pair.

#### Check open Gateway exec streams

Send an authenticated `GET /v1/gateway/exec-status` to each Gateway Pod using
an existing Gateway bearer credential and the configured TLS trust. A
successful response reports `openExecStreams` and `draining` for that process.
The count covers exec requests while the Gateway resolves their routes, waits
for the backend, or relays output. An idle HTTP/2 connection contributes zero.

Query Pods individually during a rolling handoff so every process serving or
draining traffic is covered. Treat a missing endpoint, failed response, or
missing count as unknown. Fence new exec requests before relying on zero for
maintenance. The status endpoint accepts requests from a draining Gateway while its
listener is reachable.


For pre-0.5 clone-mode workspaces, preserve pod-local changes and move the checkout to shared storage before enabling launches. Inventory earlier pods, RBAC, SSH Secrets and per-workspace PVCs before removal.

## Warm pods and prepared checkouts

Standard can opt in to dynamic sizing with `controller.pool.warmPoolSizing: {min: 1, max: 6}`.
Both bounds are required and must be integers with `1 <= min <= max <= 64`. Omit the setting for
fixed sizing. Until the plugin has a complete lead-time sample, it uses `warmPoolCount` within the bounds.

The plugin multiplies the rate of unique eligible workspace launches over five minutes by the p90 lead
time, rounds up, and clamps to the bounds. A lead-time sample starts before preparing a checkout and
ends when the controller first acknowledges its pod is Ready. Samples expire after 30 minutes. Ready
and preparing slots count toward capacity. The plugin grows on the next reconciliation and requires
two minutes of sustained lower demand before shrinking. Warm hits and empty-pool misses for recent
targets count toward demand. Incompatible mounts and unavailable inventories are reported separately
in controller cold-start logs. The daemon logs changes to the target, the eligible launch count, and
the measured p90.

<a name="warm-pods"></a><a name="prepared-checkouts"></a>

By default, pools use the following lifecycle.

1. **Prepare.** In **New workspace**, choosing a registered Git project and base branch tells the daemon its target, together with the selected **Execution**. The plugin creates a detached checkout at its final path, `<PASEO_HOME>/worktrees/<project hash>/<id>`, which is the layout Paseo uses for its own worktrees. It does not run repository hooks. The checkout's Git metadata is parked under `<repository>/.git/paseo-sandbox-reserved/<id>`, so `git worktree list` and Paseo do not show it while it is reserved.
2. **Warm pod.** For each controller pool with `warmPoolCount: N`, the plugin keeps N reserved checkouts and publishes their mount plans to the controller. Each pod mounts the worktree, the repository's Git metadata and read-only source checkout, and the linked submodule Git metadata used by a cold launch. Repositories with gitlinks in an authorized warm pool are prepared automatically. The plugin checks the base against origin's default branch or the repository's existing daemon-side base policy, verifies every recorded gitlink, and uses Git to initialize missing submodule repositories. It accepts HTTPS and Git SSH URLs on the parent origin's host and port, including relative URLs that Git resolves there. Unsafe URLs, mismatched Git configuration or checkout data, or an unreachable origin fall back to a normal cold checkout. Repositories without gitlinks do not need an origin for warming. Configured setup commands and Paseo workspace scripts keep their normal post-claim timing. Warm pods carry the labels `paseo.dev/pool=<pool>` and `paseo.dev/reservation=<id>`. The controller must report Ready before the checkout is eligible for a warm claim, and it checks readiness and the exact mount plan again at assignment.
3. **Claim.** When a workspace is created from that project and base, Paseo's worktree manager hands it a reserved checkout. The plugin restores the Git metadata, checks that the checkout is untouched and that the base still points to the prepared commit, then creates the workspace branch in place. The path, inode and index stay the same. Paseo then adopts the worktree and runs its native setup with the selected Execution. The first launch claims the warm pod reserved for that checkout by adding its `paseo.dev/assignment` label, keeping the same pod and UID. Pods are never reassigned.
4. **Moving bases.** Paseo fetches the base when it creates a workspace, so the base usually moves between preparation and claim. A reserved checkout without a verified submodule plan follows its base in place: on every planner pass, and again at claim, an untouched checkout is moved to the base's current commit with `git checkout --detach`. Between claims this happens through the parked metadata, so the checkout never appears as an existing worktree. A commit that cannot be applied is skipped until the base moves again. Its path, reservation and warm pod stay the same, because the pod mounts the path and its revision does not include the commit. A checkout with a verified submodule plan is replaced when its base or setup policy changes. When the base moved after the last refresh, New workspace does not wait for the update. It hands over the workspace on its branch at the reserved commit and claims its warm pod immediately, while the branch moves to the base in the background with `git reset --keep`. Every agent, terminal and command in that workspace, including Paseo's setup, waits up to 10 seconds for the move to finish, so nothing ever runs on the old commit. If `paseo.json` or `.paseo/` differ between the two commits, the update happens before the handover instead. A change made through Paseo during the window (a saved file or a commit) is never overwritten: the move fails, and launches in that workspace report the reason and the command to finish it by hand. See [parallel warm claim](parallel-warm-claim.md). To keep that update small, the plugin fetches each reserved base in the background, every 3 minutes ± 1 minute. It fetches only remote-tracking bases such as `origin/main`, with a one-ref refspec, so no local branch, tag, other remote ref, `FETCH_HEAD` or worktree changes. It uses the daemon user's own Git configuration and credential helpers and never prompts. A symbolic remote-tracking ref is never fetched, and the remote's own fetch mappings and mirror setting are ignored for this fetch. A failed fetch is logged once, with Git's reason, and retried with backoff up to 30 minutes; the reserved checkout simply keeps the last fetched base. While that fetch runs, a `git fetch` the user starts on the same branch can briefly fail on a held lock; rerunning it is enough. Workspaces can write the repository's `.git`. So before every Git command it runs on the daemon, the plugin reads the effective configuration and overrides the keys that could make Git execute something or leak credentials:
- **Execution:** hook files and `hook.*` entries, fsmonitor, and the askpass, alternate-refs and proxy commands (proxy commands are disabled through `GIT_PROXY_COMMAND`); upload-pack is also pinned on the fetch command line.
- **Credentials and SSH:** credential helpers and the SSH command come only from the daemon user's global and system configuration.
- **TLS and proxy:** TLS verification, the CA bundle and the HTTP proxy come from the daemon's own configuration or the system defaults.
- **Transports:** only https and ssh are allowed, plus file for a remote that is a local path.
- **Tool programs:** filter, diff, merge and LFS programs that the repository's own tooling installs (git-crypt, nbstripout, git-lfs) are kept only if they are exactly what the repository had when the plugin first saw it (recorded in `.sandbox-reservations/git-trust.json`), and only for a checkout whose metadata still resolves to the repository the daemon registered. Trust covers the configured command, not what it runs: a program given as a path inside the repository, such as `./scripts/clean.sh`, runs a file that workspaces can modify, so configure such tools with absolute paths outside the checkout. LFS endpoints, bundle URIs and partial-clone lazy fetches are pinned or disabled. Two gaps remain until workspaces see `.git` read-only:
- a tracked `.lfsconfig` can still choose the LFS endpoint for a reservation checkout (credentials are matched by host);
- trust for programs is recorded the first time the plugin sees a repository, so a repository tampered with earlier is trusted as found.

Register projects by their real path; a symlinked path gets no prepared checkouts, and the daemon log says so.

The background fetch also pins each remote's URL as first seen (`fetch-urls.json`). It refuses to fetch when that URL changes or the repository rewrites URLs with `url.*`. These checks are defence in depth: the read-only mount of `.git` in workspaces is the primary protection.
5. **Fallback.** If there is no reserved checkout, or a check fails, Paseo checks out normally. If the in-place update fails, the reservation and its warm pod are kept for the next workspace. If the claimed checkout has no warm pod for the selected pool, the workspace starts cold with the same exact mounts. Checkouts of existing branches and change requests always use Paseo's normal path.

**Persistent checkouts without standby Pods.** To keep one fully populated checkout per
pool, add `warmTargets` to the host plugin settings. This example uses a registered
Git project on two pools of an existing Gateway connection. Replace the IDs and
remote-tracking ref with your own. Each target must match a daemon-side
`worktreeSetup` entry for the repository and pool.

```json
{
  "warmTargets": [
    { "mode": "files-only", "projectId": "prj_example", "connectionId": "demo", "pool": "build", "ref": "refs/remotes/origin/main" },
    { "mode": "files-only", "projectId": "prj_example", "connectionId": "demo", "pool": "test", "ref": "refs/remotes/origin/main" }
  ]
}
```

- Before enabling a target, set the controller pool's `warmPoolCount` to zero,
  omit `warmPoolSizing`, and verify both discovery and the absence of standbys.
  Changing the count can change the execution revision. First establish compatibility
  with every assigned or parked workspace and any retained session or recovery
  state. Leave the existing configuration in place if compatibility is uncertain.
- Each connection and pool can have one target, up to 20 targets per host.
  Use one daemon owner. Preparation resumes once a Paseo callback supplies the
  project directory API after startup. The target stays configured without recent
  use. The base ref must already resolve in the registered checkout. Fetch it
  through your normal authorized workflow first. The daemon checks the current
  project, grant, setup rule, origin and [submodule destinations](warm-submodule-endpoints.md). An unavailable directory or Gateway suspends preparation.
- For a branch-off request, the daemon matches the project, pool, privilege, base
  and exact branch and slug. Ambiguous or canceled requests cannot claim a spare.
  It checks the reserved files and recursive gitlinks again
  before creating the branch in place. A miss takes the normal checkout path.
  Configured setup still runs after checkout. The assigned workspace follows its
  normal launch process. The daemon replenishes the spare in the background,
  one preparation at a time. Allow disk and inode space for the new copy.
- A reservation event with `mode: files-only` and outcome `ready` means the
  files are prepared. These checkouts have no Pod lease or warm Pod inventory
  entry. They do not start a workspace or change its parking status. If the
  daemon reports `submodule-destination-unapproved`, review the destination
  policy above. Cached modules require the same approval.
- To disable a target, remove its entry while this plugin version is running.
  Allow cleanup to finish. Inspect retained checkouts separately. An uncertain
  checkout and its journal stay in place and block refill for that pool.
  If the inventory cannot be read, the daemon pauses reconciliation and retries
  the scan before assuming a slot is free. Let shutdown finish before a
  downgrade, finish in-flight claims and stop the newer publisher. Keep Pod
  counts at zero with automatic sizing disabled through rollback. Older plugins
  ignore the separate `files-` records but can resume publishing ordinary warm
  reservations if the controller allows them.

**How the pool picks a project and base.** Each New workspace draft and each created workspace records its (project, base branch) as the most recent target for its Execution pool. A pool with `warmPoolCount: N` assigns its N slots round-robin to its N most recently used targets. A target expires after 7 days without use. After a claim, the pool prepares a replacement for the same target. A draft whose target has no reserved checkout yet also gets one unbound checkout for 10 minutes, so Local and cold launches still skip the Git checkout. The draft's Execution decides which reserved checkout a new workspace claims first.

**Cleanup.** The plugin removes an unclaimed checkout only while it is still clean, detached at its recorded commit, and still points at its own metadata: when its target ages out, its pool is disabled, or it is replaced. A checkout that fails these checks is kept and marked retained, never deleted. After a restart, interrupted preparations and claims are finished or rolled back, and orphaned parked metadata is swept by the same rules. Claimed checkouts belong to their workspace and are never touched again. The controller deletes unassigned warm pods whose reservation disappears, whose paths no longer match, or whose pool, provider files or optional mounts changed. It never deletes assigned pods.

**Checkouts from v0.6.x.** The v0.6 prepared checkouts were named `<worktrees>/<project hash>/paseo-prepared-<uuid>`, on a branch of the same name. A claimed one became the workspace's own directory, so the name alone does not mean it is unused. When New workspace targets the project (at most every 30 minutes), the plugin removes such a checkout and its branch only if all of these hold:
- a v0.6 record under `<PASEO_HOME>/.prepared-worktree-*/` (or next to the file named by `PASEO_SANDBOX_PREPARED_WORKTREE_CONFIG`, if v0.6 used one) shows it was prepared and never claimed, and there is no `claimed-*.json` receipt for it; without such a record the checkout is kept;
- no Paseo workspace uses the directory, across every page of the workspace list and compared by real path (a failed or partial listing skips the sweep);
- it is a registered worktree still on its own `paseo-prepared-<uuid>` branch;
- it has no tracked or untracked changes, and its only ignored files are dependency or build output such as `node_modules`, `.venv`, `dist` or `target` (an ignored `.env` keeps it);
- its commit is on a remote-tracking branch.

It also removes leftover Git metadata of prepared checkouts whose directory is gone. It never runs a repository-wide `git worktree prune`. Every checkout it keeps is logged with the reason, and unregistered leftover directories are only reported. To remove one by hand, check the same conditions, then run `git -C <repo> worktree remove --force <dir>` and `git -C <repo> branch -D <branch>`.

**Upgrading from trusted shared-project standbys.** `trustedSharedProjects` and the image-warmer Deployment were removed. Rendering a pool that still sets `trustedSharedProjects` fails with a migration message. Delete the setting and keep `warmPoolCount`. Unassigned standbys from the old pool have no reservation, and the controller deletes them on its first reconcile. Assigned pods keep running until their workspace stops. The daemon variables `PASEO_SANDBOX_PROJECT_CLI` and `PASEO_SANDBOX_PROJECT_DAEMON` are no longer read. Image pre-pulling was dropped, so a miss (a target outside the recent list, or a pool mismatch) is a normal cold start, including any image pull on a new node.

Paseo 0.18 has no API for adopting a reserved worktree. Parking the metadata is how the plugin works within that limit. [The proposed native API](paseo-worktree-reservations.md) would replace parking.

Warm pods are replaced whenever a provider file in the daemon home changes, and each launch sends the plugin's current provider revision. The controller claims only a warm pod built for that revision and otherwise starts the workspace cold. To track additional daemon-side files, set `PASEO_SANDBOX_PROVIDER_FILES` on the daemon to a JSON array of their canonical paths.

Grant Git credential access per pool with explicit read-only
`poolDefaults.sharedHome.mounts` entries for only the helper
configuration and credential files required by that pool. The installation
supplies the files and configures its Git transport. Set
`PASEO_SANDBOX_GIT_CREDENTIAL_FILES` on the daemon to a JSON object keyed by
Gateway connection ID and pool ID, for example
`{"standard":{"standard":["/home/paseo/.config/git-credentials/kubepools"]}}`.
Use the canonical daemon paths of the mounted files. The publisher includes
their file metadata in the pool revision, causing the controller
to replace unclaimed warm pods when the files change. The plugin does not
read credential contents.

### Why did my workspace start cold?
<a name="cold-start-reasons"></a>

A launch that finds no matching warm pod starts cold, with the same mounts. The controller logs why as one JSON line, and the daemon log repeats it with the controller's summary:

```text
KubePools: workspace <id> (standard) started cold: the warm pod was built before its credentials/provider files changed.
```

Each warm pod the launch skipped is a `"warm pod skipped"` line with its reason. The cold start itself is a `"cold start: <summary>"` line and a `ColdStart` Event on the controller's Deployment. Each warm pod the controller deletes is a `"warm pod discarded"` line and a `WarmPodDiscarded` Event on that pod. Workspace pods the controller stops log `"workspace deleted"` and record a `SandboxDeleted` Event. The daemon log also says when the controller replaced a reservation's warm pod, and when publishing the pool fails or recovers.

Compatible standbys stay available while the daemon prepares replacement checkouts
and the controller waits for their pods to become Ready. During rotation, each
pool can have up to twice its current standby target, including starting and
terminating pods. Scaling to zero drains the pool without creating replacements.
A checkout that fails verification is removed from the claimable inventory, and
a stalled replacement retries with backoff.

Runtime rollouts require explicit approval for standby overlap. Set
`controller.rollingUpdate.warmCompatibility` to `{from: "<previous hash>", to: "<target hash>"}`
using the `PASEO_SANDBOX_POD_REVISION` values rendered for the two releases.
Approve only a transition whose standby runtimes are compatible for the pool.
The controller still requires matching pool, credential, checkout and mount
data. Missing or incompatible reservations fall back to preparing a verified
checkout.

| Reason | Meaning | What to do |
|---|---|---|
| `reservation-gone` | The daemon no longer reserves the pod's checkout: it was claimed, its target aged out, or the pool shrank. | Nothing; a replacement is prepared for recent targets. |
| `inventory-expired` | The daemon stopped refreshing its pool for over 30 seconds (daemon down, Gateway unreachable). | Check the daemon and the Gateway connection. |
| `inventory-invalid` | The daemon published a pool the controller rejected; the detail has the validation error. | Fix what the error names, often `warmPoolCount` or volume paths. |
| `no-inventory-after-restart` | The controller restarted and the daemon has not published since (pods are kept for 30 seconds). | Nothing if the daemon is running. |
| `pod-not-live` | The pod failed or was evicted (the detail has its phase and reason), or it is being deleted (`deleting`). | Check node pressure and the pod's events. |
| `checkout-mismatch` | The pod was built for another checkout. The detail names the field: `worktree`, `repository`, `git-layout`, `git-admin`, `ssh-files` (the pool's SSH files differ from the launch's) or `git-submodules` (the checkout's initialized submodules changed since the pod was built, as after a worktree setup). | Nothing; a launch outside the recent targets is a normal cold start. |
| `revision-mismatch` | The pod was built from older settings. The detail names what changed: `pool`, `credentials/provider files`, `optional mounts` or `pod shape`, or says `built by an older controller` for pods built before controllers recorded the components. | Nothing; the pod is replaced on the next publish. |
| `idle-timeout` | A workspace pod ran nothing for the pool's idle time. | Raise the pool's idle time if needed. |
| `stranded-claim` | A warm pod's claim landed after the workspace's own cold pod started. | Nothing. |
| `deleted-by-request` | Paseo stopped the workspace. | Nothing. |

```sh
# The controller's reasons, newest last
kubectl -n <namespace> logs deploy/<controller> | grep -E '"warm pod (discarded|skipped)"|"cold start|"workspace deleted"'
# Events, on warm pods and on the controller
kubectl -n <namespace> get events --field-selector reason=ColdStart
kubectl -n <namespace> get events --field-selector reason=WarmPodDiscarded
# The daemon's side
grep 'KubePools' "${PASEO_HOME:-$HOME/.paseo}/daemon.log" | grep -E 'started cold|replaced the warm pod|publish'
```

Records carry the pod name, pool, principal, reservation id and reason only. The revision components are short digests stored as pod annotations (`paseo.dev/rev-pool`, `paseo.dev/rev-credentials`, `paseo.dev/rev-mounts` and `paseo.dev/rev-shape`), never the settings or credentials themselves.

### When a workspace pod dies
<a name="crash-recovery"></a>

Workspace pods run with `restartPolicy: Never`, so a pod whose main container is OOM-killed, whose Docker or MCP relay sidecar exits, or which the node evicts never serves its workspace again. The controller detects such a pod as soon as the daemon asks about it (a launch, or a status check after an agent's turn failed), or otherwise in its sweep, within a minute. It records why, as a `"workspace failed"` JSON line and a Warning `SandboxFailed` Event on the pod, for example `OOMKilled in main (limit 6Gi)`. Some container runtimes miss the kernel's OOM kill and report an `Error` with exit code 137 instead; for a container with a memory limit the controller then says `Killed in main (exit code 137, likely out of memory; limit 6Gi)`. Then it deletes the pod through the normal path, so the session state is handed over as on a stop. The next launch starts a replacement, warm if a matching warm pod exists, and reports what it replaced. The daemon log says `workspace restarted for workspace <id>: OOMKilled in main (limit 6Gi)`, and the workspace badge shows `restarted (OOMKilled)` for 10 minutes. The badges read the daemon's own record of what its launches and agents saw, in one call for all of them, every minute while something restarted and backing off to every 5 minutes otherwise, so a restart can take up to 5 minutes to appear. They never poll the controllers.

An agent whose turn was cut short by the crash is reopened on the replacement and told once: "The workspace pod restarted (OOMKilled in main (limit 6Gi)). Running processes and Docker containers were lost. Continue where you left off." The plugin sends it at most once per crash, only to an agent whose turn failed within 2 minutes of the pod stopping (an idle agent whose later turn fails for another reason is not told), never to background helpers, and only if no turn has started since the failure, for example from a message you sent. It never reopens an agent while it has a turn running, so it does not interrupt yours. A message you send at the same moment as the plugin's final check can still race with it.

**Crash loop.** If a replacement dies again within 10 minutes of starting, the controller keeps it for inspection and does not replace it again. Launches then fail with `The workspace crashed again (…) N min after it was restarted…`, and the badge shows `crashed (OOMKilled)` until a launch succeeds or the workspace is stopped. The kept pod is still removed by the pool's idle timeout, which ends the guard like a stop: the next launch starts a fresh pod. Each crash still produces its log line and Event. Raise the pool's limits if needed (`container.resources`, `docker.resources`), then stop the workspace in Paseo, which clears the guard, and launch again. The guard is kept in the controller's memory: after a controller restart, one more replacement is allowed.

```sh
kubectl -n <namespace> get events --field-selector reason=SandboxFailed
kubectl -n <namespace> logs deploy/<controller> | grep '"workspace failed"'
```

### When a pool changes
<a name="pool-change"></a>

Changing a pool (resources, environment, mounts, sidecars) restarts the controller with the new settings. Workspace pods built from the old settings are not refused any more. The next launch in such a workspace replaces its pod through the normal path: a `"workspace deleted"` JSON line with reason `profile-changed`, a `SandboxDeleted` Event, and a replacement with the new settings. The daemon log and the workspace badge say `restarted (pool changed)`. An agent whose turn ended when the controller restarted is reopened on the new pod and told once: "The workspace was restarted because its pool changed. Running processes and Docker containers were lost. Continue where you left off."

Only settings that shape the pod count: a new label, description, idle time, warm-pool size or `poolChange` doesn't replace running workspaces. (Workspaces started before this release compare the whole pool, so any edit replaces them once.)

By default (`poolChange: graceful`) a pod that still has a command open through Paseo (an agent's harness, a terminal, a script) keeps serving, new commands included, and is replaced at the first launch after they all end. Processes left running in the background and Docker containers don't count. Set `poolChange: immediate` on a pool (or in the pool-wide block) for settings that must apply at once, such as a removed mount or a tightened security context: its pods are replaced at the next launch even while commands run in them. A status check never replaces a pod with commands running. Stop a workspace in Paseo to apply a change to it right away. Pool-change replacements don't count toward the crash-loop guard.

Today a controller restart also ends the commands it was streaming, so after a pool change no command is running and the next launch replaces the pod.

### When Paseo restarts an agent's process
<a name="respawn"></a>

Paseo can start an agent's harness again with the command it saved, for example when you send a message to an agent whose process ended, without running the plugin's launch hook. If the workspace is gone by then (stopped, replaced after a crash, or never started after a pool change), the launcher asks the plugin, over a socket only the daemon user can open (`$PASEO_HOME/.kubernetes-sandbox/ensure.sock`), to start it again. The plugin runs the same launch as the hook, with all its checks, and the launcher retries once. If the plugin can't start it (for example the crash-loop guard holds it), the launcher prints why and exits 125. Agents opened before this release use their saved command without the socket until they are reopened. After a daemon restart, Paseo reopens agents through the launch hook, which also makes the socket usable again. With `poolChange: immediate`, a respawned harness that finds a stale pod restarts it like a launch would, even while other commands run in it.

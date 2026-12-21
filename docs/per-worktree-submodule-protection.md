# Protecting per-worktree submodule configuration

In a linked checkout, Git can initialize a submodule repository under
`<commonDir>/worktrees/<admin>/modules`. That directory is currently part of the
workspace's writable admin mount. The module repository contains its config and
hooks alongside the index, HEAD, and transient files such as `index.lock`.
Making its config file read-only alone leaves other configuration and hook
paths writable. Making the whole repository read-only prevents ordinary Git
writes there.

## Launch and reservation contract

For linked checkouts, create an empty `modules` directory in the workspace
admin directory on the daemon and bind that exact directory read-only inside
the pod. Refuse a nonempty directory, symlink, or non-directory entry. Report
the affected checkout and direct the operator to recreate it with trusted
worktree setup. Validate on launch and after trusted setup, before publishing
a reservation. Apply the same check to the parked source admin directory and
to reused or claimed reservations. Coordinate preparation and claim through
the existing reservation locks so the check and mount refer to the same admin
directory.

Mount the directory at `<gitDir>/worktrees/<admin>/modules`, using the actual
live or parked admin subPath. Require the exact repository volume, mount path,
subPath, and read-only flag in session admission and both Docker admission
policies. Check all allowed mappings for aliases that would expose the
directory writable. Include the mount contract in warm pod compatibility so
pods prepared before the change are replaced before reuse.

## Writable submodules

Have trusted setup populate submodules as linked worktrees of repositories
under the common Git directory's `modules/` tree. Use the superproject's
recorded gitlink commit for each checkout, including nested submodules. The
existing module mounts can then keep the shared config and hooks read-only
while giving Git writable object, ref, and index paths and pod-local reflogs.

Verify each module checkout's `.git` pointer and the admin `commondir` and
`gitdir` files. Bind the checkout pointer read-only or establish an equivalent
daemon-side trust check for every consumer of that pointer. Shared module config
and its includes must resolve outside workspace-writable storage. Where
`extensions.worktreeConfig` is active, protect each applicable
`config.worktree` file as part of the mount contract, including an empty
daemon-created file when Git would otherwise see an absent path. Verify that
other mounts cannot expose these files writable and apply these checks
recursively.

Existing per-worktree repositories may contain local changes or commits. Keep
them intact and leave migration to an explicit operator action. Trusted setup
for new workspaces should preserve each gitlink commit and run before the pod
mounts are established.

## Verification and rollout

- Use local repositories to verify the default linked-checkout layout and the
  setup-created common-module layout, including nested submodules. Confirm
  that an initialized legacy checkout is refused with its contents intact.
- In fresh and prewarmed Standard and Docker pods, verify that Git cannot
  initialize a per-worktree module and that attempts to write protected
  config paths fail. Commit a benign change in a setup-created linked
  submodule to verify the writable paths.
- Exercise all admission policies with absent and mismatched mounts, and
  check admission cost at the 128-module limit. Exercise claim from a parked
  reservation and verify old warm pods are replaced.
- After rollout, verify existing supported workspaces and the daemon's
  submodule status and diff behavior before removing the interim
  `diff.ignoreSubmodules=all` setting in a separate change.

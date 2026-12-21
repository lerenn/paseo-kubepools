{{- define "kubepools.submodulePathsBound" -}}
variables.submodules.all(e, size(e.split(':')) == 2 &&
  size(e.split(':')[0]) <= 1024 &&
  e.split(':')[0].matches('^[A-Za-z0-9._+()@-]([A-Za-z0-9._+() @-]{0,253}[A-Za-z0-9._+()@-])?(/[A-Za-z0-9._+()@-]([A-Za-z0-9._+() @-]{0,253}[A-Za-z0-9._+()@-])?)*$') &&
  !('/' + e.split(':')[0] + '/').matches('/([.][.]?|[.][gG][iI][tT]|worktrees)/') &&
  e.split(':')[1].matches('^[A-Za-z0-9._+()@-]([A-Za-z0-9._+() @-]{0,126}[A-Za-z0-9._+()@-])?$') &&
  !e.split(':')[1].matches('^([.][.]?|[.][gG][iI][tT])$')) &&
variables.subNames.all(module, variables.subNames.all(other, !module.startsWith(other + '/') || module.startsWith(other + '/modules/'))) &&
['/objects', '/refs', '/refs/replace', '/logs'].all(k,
  variables.subPaths.filter(p, !p.contains('/worktrees/') && p.endsWith(k)) ==
    variables.submodules.map(e, e.split(':')[0] + k)) &&
['/commondir', '/gitdir', '/logs'].all(k,
  variables.subPaths.filter(p, p.matches('/worktrees/[^/]+' + k + '$')) ==
    variables.submodules.map(e, e.split(':')[0] + '/worktrees/' + e.split(':')[1] + k)) &&
variables.subPaths.filter(p, p.matches('/worktrees/[^/]+$')) ==
  variables.submodules.map(e, e.split(':')[0] + '/worktrees/' + e.split(':')[1])
{{- end -}}

package sessionstorage

import (
	"errors"
	"path/filepath"
)

func (m Mapping) valid() bool {
	switch m.Harness {
	case "claude":
		return m.Directory == "projects"
	case "codex":
		return m.Directory == "sessions" || m.Directory == "archived_sessions"
	default:
		return false
	}
}

// Command keeps the harness settings and credentials in their configured
// directory and links only the persisted session directories.
func Command(mappings []Mapping, workspace string, command []string) ([]string, error) {
	root, err := child(Mount, workspace)
	if err != nil {
		return nil, err
	}
	args := []string{"sh", "-c", linkSessionState, "workspace-session-storage"}
	for _, mapping := range mappings {
		if !mapping.valid() {
			return nil, errors.New("invalid session storage mapping")
		}
		args = append(args, mapping.Harness, mapping.ConfigDir,
			filepath.Join(root, mapping.Harness, mapping.Directory),
			filepath.Join(mapping.ConfigDir, mapping.Directory))
	}
	args = append(args, "--")
	return append(args, command...), nil
}

const linkSessionState = `
original_umask=$(umask)
umask 077
while [ "$1" != "--" ]; do
  harness=$1; config=$2; target=$3; link=$4; shift 4
  case "$harness" in
    claude) effective=${CLAUDE_CONFIG_DIR:-${HOME}/.claude} ;;
    codex) effective=${CODEX_HOME:-${HOME}/.codex} ;;
  esac
  if [ "$effective" != "$config" ]; then
    echo "Workspace $harness config directory differs from its session persistence mapping." >&2
    exit 126
  fi
  [ -d "$target" ] && [ -w "$target" ] &&
    mkdir -p -- "$config" &&
    { ln -sT -- "$target" "$link" 2>/dev/null || [ "$(readlink -- "$link")" = "$target" ]; } ||
    { echo "Workspace $harness session directory is unavailable or already contains other data." >&2; exit 126; }
done
shift
umask "$original_umask"
exec "$@"
`

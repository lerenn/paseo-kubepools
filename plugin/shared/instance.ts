// Display only. Use the exact physical name for lookups and React keys.
export function instanceLabel(name: string) {
  return name.replace(/^sbx-([0-9a-f]{32})$/, "workspace-$1");
}

import { useState } from "react";
import { Icon } from "@getpaseo/plugin/client/ui";
import { Pressable, Text, View } from "react-native";
import type { WorkspaceProgress, WorkspaceSetup } from "../shared/contracts.js";
import { worktreeSetupEntry, type Configuration } from "../shared/settings.js";
import { Badge, Button, Card, Field, type Theme } from "./components.js";

type Entry = Configuration["worktreeSetup"][number];
const entrySchema = worktreeSetupEntry;

export const setupLabels: Record<WorkspaceSetup["state"], string> = {
  pending: "Setting up…",
  done: "Worktree setup complete",
  failed: "Setup failed",
};

export function launchLabel(progress?: WorkspaceProgress, reconnecting = false): string | undefined {
  if (!progress) return undefined;
  if (progress.checkout === "failed") return "Checkout failed";
  if (progress.checkout === "moving") return "Updating checkout…";
  if (progress.setup?.state === "failed") return progress.setup.provisioning ? "Workspace provisioning failed" : setupLabels.failed;
  if (progress.instanceLookupError === "unauthorized") return "Workspace access denied";
  if (progress.setup?.state === "pending") return progress.setup.provisioning ? "Provisioning workspace…" : setupLabels.pending;
  if (progress.sandbox === "starting") return "Provisioning workspace…";
  if (progress.sandbox === "failed") return "Workspace failed";
  if (progress.sandbox === "running") return "Workspace ready";
  if (progress.sandbox === "unknown") {
    if (progress.instanceLookupError === "controller-draining") return "Waiting for previous controller";
    return reconnecting ? "Workspace reconnecting…" : "Workspace status unavailable";
  }
  if (progress.sandbox === "stopping") return "Workspace stopping";
  if (progress.sandbox === "stuck") return "Workspace stuck stopping";
}

// The argv exactly as it runs: one quoted word per argument, no shell.
export const argvText = (command: readonly string[]) => command.map((word) => JSON.stringify(word)).join(" ");

type Draft = { repository: string; command: string; pools: string; timeout: string; baseBranches: string };

function parseEntry(draft: Draft) {
  let command: unknown;
  try {
    command = JSON.parse(draft.command);
  } catch {
    return { error: 'Enter the command as a JSON list of arguments, such as ["asdev", "worktree", "adopt"].' };
  }
  const pools = draft.pools.split(",").map((value) => value.trim()).filter(Boolean);
  const baseBranches = draft.baseBranches.split(",").map((value) => value.trim()).filter(Boolean);
  const parsed = entrySchema.safeParse({
    repository: draft.repository,
    command,
    ...(pools.length && { pools }),
    ...(baseBranches.length && { baseBranches }),
    ...(draft.timeout.trim() && { timeoutSeconds: Number(draft.timeout) }),
  });
  return parsed.success ? { entry: parsed.data } : { error: parsed.error.issues.map(({ path, message }) => `${path.join(".") || "entry"}: ${message}`).join("; ") };
}

export function WorktreeSetupCard({ theme, entries, disabled, onSave }: {
  theme: Theme;
  entries: readonly Entry[];
  disabled: boolean;
  onSave(entries: Entry[]): Promise<void>;
}) {
  const [draft, setDraft] = useState<Draft | null>(null);
  const [help, setHelp] = useState(false);
  const [expanded, setExpanded] = useState<string | null>(null);
  const text = { color: theme.colors.foregroundMuted, fontSize: 14, lineHeight: 21 };
  const result = draft && parseEntry(draft);
  return (
    <Card theme={theme} icon="Terminal" title="Worktree setup"
      headerControl={!draft && (
        <Pressable accessibilityRole="button" accessibilityLabel="About worktree setup" aria-expanded={help}
          onPress={() => setHelp(!help)} style={{ padding: 10 }}>
          <Icon name="Info" size={17} color={theme.colors.foregroundMuted} />
        </Pressable>
      )}
      headerActions={!draft && (
        <Button theme={theme} label="Add setup" icon="Plus" primary disabled={disabled || entries.length >= 50}
          onPress={() => setDraft({ repository: "", command: "", pools: "", timeout: "600", baseBranches: "" })} />
      )}>
      {(help || draft) && (
        <View style={{ gap: 6, padding: 12, borderRadius: 10, backgroundColor: theme.colors.surface2 }}>
          <Text style={{ ...text, color: theme.colors.statusWarning }}>Setup runs once before launch on the daemon with its Git credentials.</Text>
          <Text style={text}>Paseo verifies the checkout against a commit from an allowed origin branch. Protect those branches. A wildcard (*) allows any commit origin serves, including workspace pushes.</Text>
        </View>
      )}
      {entries.length === 0 && !draft && <Text style={text}>No worktree setup is configured.</Text>}
      <View>
        {entries.map((entry, index) => {
          const key = `${index}:${entry.repository}`;
          const open = expanded === key;
          const name = entry.repository.replace(/\/+$/, "").split("/").slice(-2).join("/");
          const count = entry.pools?.length ?? 0;
          const timeout = entry.timeoutSeconds % 60 ? `${entry.timeoutSeconds} s` : `${entry.timeoutSeconds / 60} min`;
          return (
            <View key={key} style={{ borderTopWidth: 1, borderColor: theme.colors.border }}>
              <Pressable accessibilityRole="button" accessibilityLabel={`Setup for ${entry.repository}`} aria-expanded={open}
                onPress={() => setExpanded(open ? null : key)}
                style={{ flexDirection: "row", alignItems: "center", gap: 10, paddingVertical: 14 }}>
                <Icon name="GitBranch" size={17} color={theme.colors.foregroundMuted} />
                <View style={{ flex: 1, minWidth: 0, gap: 4 }}>
                  <Text numberOfLines={1} ellipsizeMode="middle" style={{ fontSize: 15, fontWeight: "600", color: theme.colors.foreground }}>{name}</Text>
                  <Text style={{ ...text, fontSize: 13 }}>{count ? `${count} pool${count === 1 ? "" : "s"}` : "All pools"} · {timeout}</Text>
                </View>
                {entry.baseBranches?.includes("*") && <Badge theme={theme} label="Any commit" tone="warning" />}
                <Icon name={open ? "ChevronDown" : "ChevronRight"} size={18} color={theme.colors.foregroundMuted} />
              </Pressable>
              {open && <SetupDetails entry={entry} theme={theme} disabled={disabled}
                remove={() => void onSave(entries.filter((_, i) => i !== index))} />}
            </View>
          );
        })}
      </View>
      {draft && (
        <View style={{ gap: 12 }}>
          <Field theme={theme} label="Repository" value={draft.repository} disabled={disabled}
            placeholder="github.com/owner/repo" hint="Matched on the source checkout's origin, or its absolute path."
            onChange={(repository) => setDraft({ ...draft, repository })} />
          <Field theme={theme} label="Command" value={draft.command} disabled={disabled}
            placeholder='["asdev", "worktree", "adopt"]'
            hint="A JSON list of arguments; no shell. It runs in the new worktree with PASEO_WORKTREE_PATH and PASEO_SOURCE_CHECKOUT_PATH set."
            onChange={(command) => setDraft({ ...draft, command })} />
          <Field theme={theme} label="Pools" value={draft.pools} disabled={disabled}
            placeholder="standard/docker" hint="Comma-separated <connection>/<pool>; empty for every pool."
            onChange={(pools) => setDraft({ ...draft, pools })} />
          <Field theme={theme} label="Timeout (seconds)" value={draft.timeout} disabled={disabled}
            onChange={(timeout) => setDraft({ ...draft, timeout })} />
          <Field theme={theme} label="Base branches" value={draft.baseBranches} disabled={disabled}
            placeholder="main" hint={'Comma-separated branches of origin a workspace\'s base must be in the history of; empty for origin\'s default branch. "*" accepts any commit origin serves.'}
            onChange={(baseBranches) => setDraft({ ...draft, baseBranches })} />
          {result?.entry && <Text selectable style={[text, { fontFamily: "monospace" }]}>Runs: {argvText(result.entry.command)}</Text>}
          {result?.error && draft.command && <Text style={[text, { color: theme.colors.statusDanger }]}>{result.error}</Text>}
          <View style={{ flexDirection: "row", flexWrap: "wrap", gap: 8 }}>
            <Button theme={theme} label="Cancel" disabled={disabled} onPress={() => setDraft(null)} />
            <Button theme={theme} label="Save worktree setup" primary disabled={disabled || !result?.entry}
              onPress={() => {
                if (!result?.entry) return;
                const entry = result.entry;
                void onSave([...entries, entry]).then(() => setDraft(null));
              }} />
          </View>
        </View>
      )}
    </Card>
  );
}

function SetupDetails({ entry, theme, disabled, remove }: {
  entry: Entry; theme: Theme; disabled: boolean; remove(): void;
}) {
  const [full, setFull] = useState(false);
  const { colors } = theme;
  const prefix = entry.repository.replace(/\/+$/, "") + "/";
  const preview = entry.command.map(arg => {
    const short = prefix.startsWith("/") && arg.startsWith(prefix) ? "…/" + arg.slice(prefix.length) : arg;
    return /^[a-zA-Z0-9_./…:-]+$/.test(short) ? short : JSON.stringify(short);
  }).join(" ");
  const detail = (label: string, value: string, code = false) => (
    <View style={{ flexDirection: "row", flexWrap: "wrap", gap: 6 }}>
      <Text style={{ width: 84, fontSize: 13, lineHeight: 20, color: colors.foregroundMuted }}>{label}</Text>
      <Text selectable style={{ flexGrow: 1, flexShrink: 1, flexBasis: 180, minWidth: 0, fontSize: 13, lineHeight: 20,
        fontFamily: code ? "monospace" : undefined, color: colors.foreground }}>{value}</Text>
    </View>
  );
  return (
    <View style={{ marginBottom: 14, padding: 14, paddingBottom: 6, backgroundColor: colors.surface0, borderRadius: 10, gap: 10 }}>
      {full && detail("Repository", entry.repository, true)}
      {detail("Command", full ? argvText(entry.command) : preview, true)}
      {detail("Branches", entry.baseBranches?.length ? entry.baseBranches.join(", ") : "Origin’s default branch")}
      {!!entry.pools?.length && detail("Pools", entry.pools.join(", "))}
      <View style={{ flexDirection: "row", alignItems: "center", justifyContent: "space-between", flexWrap: "wrap",
        borderTopWidth: 1, borderColor: colors.border, paddingTop: 4 }}>
        <Pressable accessibilityRole="button" accessibilityLabel="Full setup details" aria-expanded={full}
          onPress={() => setFull(!full)} style={{ flexDirection: "row", gap: 6, alignItems: "center", minHeight: 40 }}>
          <Icon name={full ? "ChevronUp" : "ChevronDown"} size={15} color={colors.accent} />
          <Text style={{ color: colors.accent, fontSize: 13, fontWeight: "500" }}>{full ? "Show less" : "Full details"}</Text>
        </Pressable>
        <Button theme={theme} label="Remove" icon="Trash2" quiet danger disabled={disabled}
          accessibilityLabel={`Remove the worktree setup of ${entry.repository}`} onPress={remove} />
      </View>
    </View>
  );
}

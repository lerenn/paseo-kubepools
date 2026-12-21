import { useState } from "react";
import { Text, View } from "react-native";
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
  const text = { color: theme.colors.foregroundMuted, fontSize: 14, lineHeight: 21 };
  const result = draft && parseEntry(draft);
  return (
    <Card theme={theme} icon="Terminal" title="Worktree setup"
      description="Run a command once per new workspace, before the workspace starts."
      headerActions={!draft && (
        <Button theme={theme} label="Add setup" icon="Plus" primary disabled={disabled || entries.length >= 50}
          onPress={() => setDraft({ repository: "", command: "", pools: "", timeout: "600", baseBranches: "" })} />
      )}>
      <View style={{ borderLeftWidth: 3, borderColor: theme.colors.statusWarning, paddingLeft: 12, gap: 6 }}>
        <Text style={[text, { color: theme.colors.statusWarning, fontWeight: "600" }]}>
          Setup runs on the daemon with its Git credentials.
        </Text>
        <Text style={text}>
          Paseo verifies checkout files against the base commit and requires the commit to come from an allowed origin branch’s history. Protect those branches. A wildcard (*) allows any commit origin serves, including commits pushed by a workspace.
        </Text>
      </View>
      {entries.length === 0 && !draft && <Text style={text}>No worktree setup is configured.</Text>}
      {entries.map((entry, index) => (
        <View key={`${entry.repository}-${index}`} style={{ gap: 10, borderTopWidth: 1, borderColor: theme.colors.border, paddingTop: 16 }}>
          <View style={{ flexDirection: "row", alignItems: "center", flexWrap: "wrap", gap: 8 }}>
            <Text selectable style={{ flexGrow: 1, flexShrink: 1, color: theme.colors.foreground, fontWeight: "600", fontSize: 14 }}>
              {entry.repository}
            </Text>
            <Button theme={theme} label="Remove" danger accessibilityLabel={`Remove the worktree setup of ${entry.repository}`} disabled={disabled}
              onPress={() => void onSave(entries.filter((_, i) => i !== index))} />
          </View>
          <Text selectable style={[text, { fontFamily: "monospace", backgroundColor: theme.colors.surface2, borderRadius: 8, padding: 10 }]}>
            {argvText(entry.command)}
          </Text>
          <View style={{ flexDirection: "row", flexWrap: "wrap", gap: 8 }}>
            <Badge theme={theme} label={entry.pools?.length ? `Pools: ${entry.pools.join(", ")}` : "All pools"} />
            <Badge theme={theme} label={`Timeout: ${entry.timeoutSeconds % 60 === 0 ? `${entry.timeoutSeconds / 60} min` : `${entry.timeoutSeconds} s`}`} />
            <Badge theme={theme} label={entry.baseBranches?.length ? `Base branches: ${entry.baseBranches.join(", ")}` : "Origin’s default branch"}
              tone={entry.baseBranches?.includes("*") ? "warning" : "muted"} />
          </View>
        </View>
      ))}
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

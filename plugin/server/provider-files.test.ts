import assert from "node:assert/strict";
import { mkdir, mkdtemp, realpath, rename, rm, symlink, writeFile } from "node:fs/promises";
import { readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { credentialRevision, providerFiles, trackedProviderFiles } from "./provider-files.js";

test("provider files are tracked by default and any rewrite changes the revision", async (t) => {
  const home = await realpath(await mkdtemp(join(tmpdir(), "provider-files-")));
  t.after(() => rm(home, { recursive: true, force: true }));
  await mkdir(join(home, ".claude"));
  await mkdir(join(home, ".codex"));
  await writeFile(join(home, ".claude/.credentials.json"), "{\"a\":1}");
  await writeFile(join(home, ".codex/auth.json"), "{}");
  await symlink(join(home, ".codex/auth.json"), join(home, ".claude/settings.json"));
  // Existing regular provider files only; symlinks and missing files are skipped.
  assert.deepEqual(await trackedProviderFiles("demo", "standard", home),
    [join(home, ".claude/.credentials.json"), join(home, ".codex/auth.json")]);
  const first = await credentialRevision("demo", "standard", home);
  // An in-place rewrite, as Claude does, changes the revision.
  await new Promise((resolve) => setTimeout(resolve, 5));
  await writeFile(join(home, ".claude/.credentials.json"), "{\"a\":2}");
  const inPlace = await credentialRevision("demo", "standard", home);
  assert.notEqual(inPlace, first);
  // So does a replacement by rename.
  await writeFile(join(home, ".claude/.credentials.json.tmp"), "{\"a\":3}");
  await rename(join(home, ".claude/.credentials.json.tmp"), join(home, ".claude/.credentials.json"));
  assert.notEqual(await credentialRevision("demo", "standard", home), inPlace);
});

test("the plugin's provider list matches the chart's sharedHome.providers files", () => {
  const helpers = readFileSync(new URL("../../charts/paseo-kubepools/templates/_helpers.tpl", import.meta.url), "utf8");
  for (const file of providerFiles) assert.ok(helpers.includes(`"${file}"`), file);
});

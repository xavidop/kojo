// Copies the JSON Schemas into public/schema/ before `astro dev` and
// `astro build` (the predev and prebuild scripts), so the site serves each at
// <base>schema/<name>.schema.json: the URL of the schema's $id and of the
// `# yaml-language-server: $schema=...` line a kojo.yaml or a skill file may
// start with.
//
// schemas/*.schema.json at the repository root is the source of truth,
// written by `make schema` from the Go structs. The copies under
// public/schema/ are a build input only and are not committed (see
// .gitignore), so they cannot drift from the source. Stale copies are removed
// first: a schema deleted at the root must not keep being published.

import { copyFileSync, existsSync, mkdirSync, readdirSync, rmSync } from "node:fs";
import { fileURLToPath } from "node:url";
import path from "node:path";

const here = path.dirname(fileURLToPath(import.meta.url));
const srcDir = path.resolve(here, "../../schemas");
const dstDir = path.resolve(here, "../public/schema");

const names = existsSync(srcDir)
  ? readdirSync(srcDir).filter((n) => n.endsWith(".schema.json")).sort()
  : [];
if (names.length === 0) {
  console.error(`copy-schema: no *.schema.json in ${srcDir}; run \`make schema\` at the repository root`);
  process.exit(1);
}
rmSync(dstDir, { recursive: true, force: true });
mkdirSync(dstDir, { recursive: true });
for (const name of names) copyFileSync(path.join(srcDir, name), path.join(dstDir, name));
console.log(
  `copy-schema: ${names.length} schemas -> ${path.relative(process.cwd(), dstDir)} (${names
    .map((n) => n.replace(".schema.json", ""))
    .join(", ")})`,
);

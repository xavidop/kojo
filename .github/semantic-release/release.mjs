// Runs semantic-release, configured by .releaserc.json at the root of the
// repository, and writes the outcome to the step's outputs for release.yml:
// new_release_published, and new_release_git_tag and new_release_version when
// a release was made. It is called from here rather than through an action
// because semantic-release 26 needs Node 26.13 or later, and JavaScript
// actions run on the runner's own Node 24.
import { appendFileSync } from "node:fs";
import semanticRelease from "semantic-release";

const result = await semanticRelease(
  {},
  { cwd: process.cwd(), env: process.env, stdout: process.stdout, stderr: process.stderr },
);

const outputs = { new_release_published: String(Boolean(result && result.nextRelease)) };
if (result && result.nextRelease) {
  outputs.new_release_git_tag = result.nextRelease.gitTag;
  outputs.new_release_version = result.nextRelease.version;
}
const lines = Object.entries(outputs).map(([k, v]) => `${k}=${v}`).join("\n") + "\n";
if (process.env.GITHUB_OUTPUT) appendFileSync(process.env.GITHUB_OUTPUT, lines);
process.stdout.write(lines);

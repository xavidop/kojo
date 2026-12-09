// Shared source for the /llms.txt and /llms-full.txt endpoints.
//
// These are rendered as ordinary Astro static endpoints (src/pages/*.txt.ts),
// so the files exist under `astro dev` AND `astro build` alike - unlike a
// build-only integration whose astro:build:done hook never runs in the dev
// server and 404s there. Every doc page's raw Markdown is read at build time
// via import.meta.glob so both endpoints render from one place.

export const LLMS_TITLE = "kōjō";
export const LLMS_DESCRIPTION =
  "kōjō (工場) is an open-source, self-hosted software factory: autonomous agents that build features, " +
  "fix bugs, review pull requests and audit security end to end, on request or on " +
  "a schedule. It is one Go binary plus Postgres and runs in your own infrastructure with any model. " +
  "Work is described by skills kept as files in a repository (.factory/skills/<name>/SKILL.md, goals.yaml, " +
  "kit.yaml); a goal critic checks each result against goals.yaml before anything is published. Repository " +
  "code runs only in sandboxes whose network egress goes through a proxy that holds the credentials, and " +
  "changes are published as draft pull requests unless a merge policy says otherwise. It connects to " +
  "GitHub, GitLab, Forgejo, Bitbucket, Slack, Mattermost, Discord, Microsoft Teams, a CLI and MCP.";
// No absolute URL here: every link in these files is built with absoluteUrl
// from Astro's own `site` and `base`, and a domain written a second time here
// is one that goes stale the day the site moves.
export const LLMS_NOTES =
  "Auto-generated from the kōjō documentation. The kojo.yaml reference page is generated from the Go structs, " +
  "and the JSON Schemas of kojo.yaml and of the skill files are served next to these files under schema/.";

// The JSON Schemas scripts/copy-schema.mjs publishes under <base>schema/, in
// the order llms.txt lists them. `kojo schema <name>` prints the same files.
export const SCHEMAS: { name: string; describes: string }[] = [
  { name: "kojo", describes: "kojo.yaml, the deployment config" },
  { name: "skill", describes: "the front matter of a SKILL.md" },
  { name: "goals", describes: "goals.yaml, a skill's acceptance criteria" },
  { name: "kit", describes: "kit.yaml, a skill's sandbox requirements" },
  { name: "factory", describes: ".factory/factory.yaml" },
  { name: "schedules", describes: ".factory/schedules.yaml" },
  { name: "config-export", describes: "the file `kojo config export` writes and `kojo config apply` reads" },
];

// Every doc page, raw (frontmatter included), keyed by project-absolute path.
const rawPages = import.meta.glob("/src/pages/docs/**/*.md", {
  query: "?raw",
  import: "default",
  eager: true,
}) as Record<string, string>;

export interface DocPage {
  /** Route-relative path, e.g. "/docs/skills". */
  path: string;
  title: string;
  /** Markdown body with the frontmatter block stripped. */
  body: string;
}

const FRONTMATTER = /^---\r?\n([\s\S]*?)\r?\n---\r?\n?/;

function routeFor(fileKey: string): string {
  let p = fileKey.replace(/^\/src\/pages/, "").replace(/\.md$/, "");
  if (p.endsWith("/index")) p = p.slice(0, -"/index".length);
  return p || "/";
}

function titleFrom(frontmatter: string, body: string, route: string): string {
  const fm = frontmatter.match(/^title:\s*(.+?)\s*$/m);
  if (fm) return fm[1].replace(/^["']|["']$/g, "");
  const h1 = body.match(/^#\s+(.+?)\s*$/m);
  if (h1) return h1[1];
  return route.split("/").pop() || route;
}

// Pages in the order of the docs sidebar (DocsLayout.astro); anything else
// follows, ordered by title.
const ORDER = [
  "/docs",
  "/docs/quickstart",
  "/docs/install",
  "/docs/concepts",
  "/docs/skills",
  "/docs/skills/skill-md",
  "/docs/skills/goals",
  "/docs/skills/kit",
  "/docs/skills/reference-repositories",
  "/docs/skills/example",
  "/docs/skills/ci",
  "/docs/built-in-skills",
  "/docs/built-in-skills/changing-code",
  "/docs/built-in-skills/reviews-and-audits",
  "/docs/built-in-skills/scheduled-upkeep",
  "/docs/schedules",
  "/docs/evals",
  "/docs/memory",
  "/docs/self-improvement",
  "/docs/knowledge",
  "/docs/config-reference",
  "/docs/models",
  "/docs/sandboxes",
  "/docs/sandboxes/sbx",
  "/docs/sandboxes/k8s",
  "/docs/sandboxes/e2b",
  "/docs/sandboxes/docker",
  "/docs/sandboxes/proxy",
  "/docs/surfaces",
  "/docs/surfaces/triggers",
  "/docs/merge-policy",
  "/docs/plan-first",
  "/docs/multi-repo",
  "/docs/red-ci",
  "/docs/campaigns",
  "/docs/agents",
  "/docs/agents/claude-code",
  "/docs/agents/codex",
  "/docs/agents/grok",
  "/docs/agents/agy",
  "/docs/mcp-servers",
  "/docs/mcp-servers/logins",
  "/docs/surfaces/github",
  "/docs/surfaces/gitlab",
  "/docs/surfaces/forgejo",
  "/docs/surfaces/bitbucket",
  "/docs/surfaces/slack",
  "/docs/surfaces/mattermost",
  "/docs/surfaces/discord",
  "/docs/surfaces/teams",
  "/docs/surfaces/linear",
  "/docs/surfaces/jira",
  "/docs/surfaces/asana",
  "/docs/surfaces/sentry",
  "/docs/surfaces/datadog",
  "/docs/manage",
  "/docs/manage/dashboard",
  "/docs/manage/cli",
  "/docs/manage/git",
  "/docs/manage/mcp",
  "/docs/manage/api",
  "/docs/manage/objects",
  "/docs/deploy",
  "/docs/deploy/compose",
  "/docs/deploy/helm",
  "/docs/cli",
  "/docs/observability",
  "/docs/observability/metrics",
  "/docs/observability/audit-log",
  "/docs/observability/reports",
  "/docs/security",
  "/docs/development",
  "/docs/development/local-stacks",
  "/docs/development/testing",
  "/docs/contributing",
];

export function collectDocs(): DocPage[] {
  const pages: DocPage[] = Object.entries(rawPages).map(([key, raw]) => {
    const route = routeFor(key);
    const m = raw.match(FRONTMATTER);
    const frontmatter = m ? m[1] : "";
    const body = (m ? raw.slice(m[0].length) : raw).trim();
    return { path: route, title: titleFrom(frontmatter, body, route), body };
  });
  pages.sort((a, b) => {
    const ia = ORDER.indexOf(a.path);
    const ib = ORDER.indexOf(b.path);
    if (ia !== -1 || ib !== -1) {
      return (ia === -1 ? Infinity : ia) - (ib === -1 ? Infinity : ib);
    }
    return a.title.localeCompare(b.title);
  });
  return pages;
}

// Absolute URL honouring the configured base and site; falls back to a
// root-relative path when the site is not configured.
export function absoluteUrl(route: string, site: URL | undefined): string {
  const base = import.meta.env.BASE_URL || "/";
  const joined = (base.replace(/\/$/, "") + route).replace(/\/{2,}/g, "/");
  return site ? new URL(joined, site).href : joined;
}

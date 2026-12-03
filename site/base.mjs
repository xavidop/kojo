// The site's origin and base path, declared once. astro.config.mjs builds the
// site with them and scripts/check-links.mjs strips the same base before it
// resolves an href against dist/, so the two can never disagree.
//
// The site is a GitHub Pages project site: https://xavidop.github.io/kojo/.
// The Pages workflow passes BASE_PATH (actions/configure-pages reports
// "/kojo"); without it the build uses "/kojo" too, so a local build and
// `astro dev` serve exactly the URLs production does. Three of those URLs are
// written down outside this site and must not move: the JSON Schemas
// (/kojo/schema/<name>.schema.json, the $id of each), the installer
// (/kojo/install.sh) and the Helm chart index (/kojo/index.yaml).
// BASE_PATH=/ builds a root site.
//
// To move to a custom domain, do BOTH: add public/CNAME with the bare domain,
// and change SITE (and the default base) to match. Doing only one leaves the
// built HTML disagreeing with where it is served.
export const SITE = "https://xavidop.github.io";

const rawBase = process.env.BASE_PATH || "/kojo";

// Always ends in a slash. import.meta.env.BASE_URL mirrors this value verbatim
// (Astro does not add the slash back), and every page and component builds
// hrefs as `${base}docs/...`: without the slash that concatenation produces
// "/kojodocs" instead of "/kojo/docs".
export const BASE = rawBase.endsWith("/") ? rawBase : `${rawBase}/`;

// The base without its trailing slash ("" for a root site), the form a
// root-relative href starts with.
export const BASE_PREFIX = BASE.replace(/\/+$/, "");

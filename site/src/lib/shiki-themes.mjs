// Shiki themes in the kōjō palette, one per site theme. The brand has four
// colours (Ink, Paper, Steel, Signal) and one rule: orange is the exception,
// not the texture. So code is set mostly in ink and steel: keys and keywords
// in full ink, punctuation and comments in steel, strings in a steel blue,
// commands and types in a deeper slate, and only numbers and constants in the
// text form of Signal. Every colour holds WCAG AA against --code-bg, --bg,
// --bg-2 and --bg-3 of its theme.
//
// The token colours match the --code-* tokens of src/styles/global.css, which
// the hand-highlighted snippets of the landing page use. Change both together.
//
// astro.config.mjs passes these as shikiConfig.themes; Shiki writes the light
// colour inline and the dark one as --shiki-dark, which DocsLayout switches to
// under the same three conditions the rest of the palette uses.

const palettes = {
  light: {
    bg: "#FBFBFA",
    fg: "#374151",
    key: "#111418",
    str: "#2F5F82",
    num: "#B03C0C",
    fn: "#3D4F6B",
    comment: "#5F6875",
    punct: "#5F6875",
  },
  dark: {
    bg: "#0C0E11",
    fg: "#C9CED6",
    key: "#F4F4F2",
    str: "#9CC0DD",
    num: "#FF8A5C",
    fn: "#B4C2D9",
    comment: "#8D96A3",
    punct: "#8D96A3",
  },
};

function theme(name, type) {
  const p = palettes[type];
  return {
    name,
    type,
    colors: {
      "editor.background": p.bg,
      "editor.foreground": p.fg,
    },
    tokenColors: [
      { settings: { foreground: p.fg, background: p.bg } },
      {
        scope: ["comment", "punctuation.definition.comment", "string.comment"],
        settings: { foreground: p.comment, fontStyle: "italic" },
      },
      {
        scope: ["string", "string.unquoted", "string.quoted", "markup.inline.raw"],
        settings: { foreground: p.str },
      },
      {
        scope: [
          "constant.numeric",
          "constant.language",
          "constant.character",
          "constant.other",
          "variable.other.constant",
          "entity.other.attribute-name",
          "variable.other.alias",
          "entity.name.type.anchor",
        ],
        settings: { foreground: p.num },
      },
      {
        // YAML and JSON keys, HTML tags, keywords and storage: the words a
        // reader scans for. Shell options (--flag) read the same way.
        scope: [
          "entity.name.tag",
          "support.type.property-name",
          "keyword",
          "storage",
          "storage.type",
          "storage.modifier",
          "constant.other.option",
          "markup.heading",
        ],
        settings: { foreground: p.key, fontStyle: "bold" },
      },
      {
        scope: [
          "entity.name.function",
          "support.function",
          "meta.function-call.generic",
          "entity.name.command",
          "entity.name.type",
          "entity.name.class",
          "support.type",
          "support.class",
          "storage.type.numeric.go",
          "storage.type.string.go",
          "storage.type.boolean.go",
          "storage.type.byte.go",
          "storage.type.error.go",
        ],
        settings: { foreground: p.fn },
      },
      {
        scope: ["variable", "variable.other", "variable.parameter", "meta.definition.variable"],
        settings: { foreground: p.fg },
      },
      {
        scope: [
          "punctuation",
          "meta.brace",
          "keyword.operator",
          "punctuation.separator",
          "punctuation.definition.sequence.item",
        ],
        settings: { foreground: p.punct },
      },
      {
        // A string's quotes stay with the string, so a value reads as one
        // coloured unit.
        scope: ["punctuation.definition.string.begin", "punctuation.definition.string.end"],
        settings: { foreground: p.str },
      },
      {
        scope: ["variable.other.normal.shell", "variable.other.positional.shell", "punctuation.definition.variable.shell"],
        settings: { foreground: p.num },
      },
      { scope: ["markup.bold"], settings: { fontStyle: "bold" } },
      { scope: ["markup.italic"], settings: { fontStyle: "italic" } },
      { scope: ["invalid"], settings: { foreground: p.key, fontStyle: "underline" } },
    ],
  };
}

export const kojoLight = theme("kojo-light", "light");
export const kojoDark = theme("kojo-dark", "dark");

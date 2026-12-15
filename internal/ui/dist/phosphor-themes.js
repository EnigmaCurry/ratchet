// Colour themes for the avatar heads that glow in a single colour (a phosphor
// screen, a hologram, or the neon in a tube). Each head keeps its own choice in avatar_config under its own
// key, and maps the theme id to its own palette.

// crt and oscilloscope
export const PHOSPHOR_THEMES = [
  { id: "green", label: "Green phosphor" },
  { id: "amber", label: "Amber" },
  { id: "greyscale", label: "Greyscale" },
  { id: "purple", label: "Purple" },
];

// echo
export const ECHO_THEMES = [
  { id: "cyan", label: "Cyan hologram" },
  { id: "green", label: "Green" },
  { id: "amber", label: "Amber" },
  { id: "greyscale", label: "Greyscale" },
  { id: "purple", label: "Purple" },
  { id: "crimson", label: "Crimson" },
];

// nixie
export const NIXIE_THEMES = [
  { id: "amber", label: "Amber neon" },
  { id: "green", label: "Green" },
  { id: "cyan", label: "Cyan" },
  { id: "purple", label: "Purple" },
  { id: "crimson", label: "Crimson" },
  { id: "greyscale", label: "Greyscale" },
];

// axiom
export const AXIOM_THEMES = [
  { id: "spectrum", label: "Spectrum" },
  { id: "green", label: "Green" },
  { id: "amber", label: "Amber" },
  { id: "purple", label: "Purple" },
  { id: "crimson", label: "Crimson" },
  { id: "greyscale", label: "Greyscale" },
];

// avatar_config key that holds each head's theme.
export const PHOSPHOR_THEME_KEYS = { crt: "crtTheme", oscilloscope: "scopeTheme", echo: "echoTheme", nixie: "nixieTheme", axiom: "axiomTheme" };

// The themes a head offers; the first is its default. Empty for heads that
// have no phosphor theme.
export function phosphorThemesFor(headId) {
  if (headId === "echo") return ECHO_THEMES;
  if (headId === "nixie") return NIXIE_THEMES;
  if (headId === "axiom") return AXIOM_THEMES;
  return PHOSPHOR_THEME_KEYS[headId] ? PHOSPHOR_THEMES : [];
}

const ALIASES = {
  "amber-crt": "amber",
  grayscale: "greyscale",
  grey: "greyscale",
  gray: "greyscale",
  monochrome: "greyscale",
  white: "greyscale",
  violet: "purple",
  ultraviolet: "purple",
  blue: "cyan",
  red: "crimson",
};

let lastRaw = null;
let lastObj = null;

// The theme id a head should use, read from its avatar_config (a JSON string
// or an object). Unknown or missing values give the head's default.
export function phosphorThemeId(avatarConfig, headId) {
  const themes = phosphorThemesFor(headId);
  if (!themes.length) return "";
  const fallback = themes[0].id;
  if (!avatarConfig) return fallback;
  let obj = avatarConfig;
  if (typeof avatarConfig === "string") {
    if (avatarConfig !== lastRaw) {
      lastRaw = avatarConfig;
      lastObj = null;
      try {
        lastObj = JSON.parse(avatarConfig);
      } catch {
        /* not JSON: no theme */
      }
    }
    obj = lastObj;
  }
  if (!obj || typeof obj !== "object") return fallback;
  const v = String(obj[PHOSPHOR_THEME_KEYS[headId]] || "").trim().toLowerCase();
  const id = themes.some((t) => t.id === v) ? v : ALIASES[v];
  return themes.some((t) => t.id === id) ? id : fallback;
}

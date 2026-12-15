// Colour themes for the avatar heads that are a single phosphor colour on a
// dark screen. Each head keeps its own choice in avatar_config under its own
// key ("crtTheme" for the "crt" head, "scopeTheme" for the oscilloscope), and
// maps the theme id to its own palette.

export const PHOSPHOR_THEMES = [
  { id: "green", label: "Green phosphor" },
  { id: "amber", label: "Amber" },
  { id: "greyscale", label: "Greyscale" },
  { id: "purple", label: "Purple" },
];

// avatar_config key that holds each head's theme.
export const PHOSPHOR_THEME_KEYS = { crt: "crtTheme", oscilloscope: "scopeTheme" };

const ALIASES = {
  "amber-crt": "amber",
  grayscale: "greyscale",
  grey: "greyscale",
  gray: "greyscale",
  monochrome: "greyscale",
  white: "greyscale",
  violet: "purple",
  ultraviolet: "purple",
};

let lastRaw = null;
let lastObj = null;

// The theme id a head should use, read from its avatar_config (a JSON string
// or an object). Unknown or missing values give "green".
export function phosphorThemeId(avatarConfig, headId) {
  const key = PHOSPHOR_THEME_KEYS[headId];
  if (!key || !avatarConfig) return "green";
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
  if (!obj || typeof obj !== "object") return "green";
  const v = String(obj[key] || "").trim().toLowerCase();
  const id = ALIASES[v] || v;
  return PHOSPHOR_THEMES.some((t) => t.id === id) ? id : "green";
}

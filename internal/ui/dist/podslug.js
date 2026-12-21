// Pod slug charset, mirroring model.PodSlugPattern (internal/model/podslug.go):
// a lowercase letter or digit, then up to 62 lowercase letters, digits,
// hyphens or underscores. The server refuses anything else for a new or
// renamed Pod; checking here gives the error before the request is sent.

export const POD_SLUG_MAX_LEN = 63;

// For an <input pattern>: browsers compile it with the `v` flag, so the
// hyphen inside the class is escaped.
export const POD_SLUG_INPUT_PATTERN = "[a-z0-9][a-z0-9_\\-]{0,62}";

const POD_SLUG_RE = /^[a-z0-9][a-z0-9_-]{0,62}$/;

export const POD_SLUG_RULE = `1-${POD_SLUG_MAX_LEN} lowercase letters, digits, hyphens or underscores, starting with a letter or digit`;

// podSlugProblem returns why slug may not be used as a new Pod slug, or ""
// when it may. Surrounding whitespace is ignored (the server trims it) and an
// empty slug is fine (the server generates one).
export function podSlugProblem(slug) {
  const s = String(slug == null ? "" : slug).trim();
  if (s === "" || POD_SLUG_RE.test(s)) return "";
  return `Pod slug must be ${POD_SLUG_RULE}.`;
}

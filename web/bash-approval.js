// Pure helpers and HTML renderers for Pod bash command approval gates (#161).
// Kept separate from web/app.js so logic stays modular and unit-testable with `node --test`.

export const DEFAULT_BASH_APPROVAL_TIMEOUT_HOURS = 24;
export const MAX_BASH_APPROVAL_TIMEOUT_HOURS = 24 * 365;
export const MAX_BASH_APPROVAL_RULES = 128;

// Mirror of internal/bashgate.StarterPresetRules() for instant client-side load.
export const STARTER_BASH_APPROVAL_RULES = Object.freeze([
  { action: "ask", pattern: "rm *../*", comment: "Ask on path-traversal deletes" },
  { action: "ask", pattern: "rm *..", comment: "Ask on path-traversal deletes" },
  { action: "ask", pattern: "rm *.. *", comment: "Ask on path-traversal deletes" },
  { action: "ask", pattern: "rm -rf /tmp/* *", comment: "Ask on multi-target rm -rf outside /tmp" },
  { action: "ask", pattern: "rm -rf /tmp/*/*", comment: "Ask on nested path or symlink subpath under /tmp" },
  { action: "ask", pattern: "rm -rf /tmp/*/", comment: "Ask on trailing-slash symlink traversal under /tmp" },
  { action: "allow", pattern: "rm -rf /tmp/?*", comment: "Allow single-segment cleanup directly inside /tmp" },
  { action: "ask", pattern: "rm -rf /var/tmp/* *", comment: "Ask on multi-target rm -rf outside /var/tmp" },
  { action: "ask", pattern: "rm -rf /var/tmp/*/*", comment: "Ask on nested path or symlink subpath under /var/tmp" },
  { action: "ask", pattern: "rm -rf /var/tmp/*/", comment: "Ask on trailing-slash symlink traversal under /var/tmp" },
  { action: "allow", pattern: "rm -rf /var/tmp/?*", comment: "Allow single-segment cleanup directly inside /var/tmp" },
  { action: "ask", pattern: "rm -r *", comment: "Ask before recursive delete (-r / -rf)" },
  { action: "ask", pattern: "rm * -r *", comment: "Ask before recursive delete (bundled/split -r)" },
  { action: "ask", pattern: "rm * -r", comment: "Ask before recursive delete (trailing -r)" },
  { action: "ask", pattern: "rm -R *", comment: "Ask before recursive delete (-R / -Rf)" },
  { action: "ask", pattern: "rm * -R *", comment: "Ask before recursive delete (bundled/split -R)" },
  { action: "ask", pattern: "rm * -R", comment: "Ask before recursive delete (trailing -R)" },
  { action: "ask", pattern: "rm --recursive*", comment: "Ask before recursive delete (--recursive)" },
  { action: "ask", pattern: "rm * --recursive*", comment: "Ask before recursive delete (--recursive)" },
  { action: "ask", pattern: "rm --force*", comment: "Ask before force delete (--force)" },
  { action: "ask", pattern: "rm * --force*", comment: "Ask before force delete (--force)" },
  { action: "ask", pattern: "find *-delete*", comment: "Ask before find -delete" },
  { action: "ask", pattern: "git push *--force*", comment: "Ask before git force push" },
  { action: "ask", pattern: "git push -f", comment: "Ask before git force push (-f)" },
  { action: "ask", pattern: "git push -f *", comment: "Ask before git force push (-f / -fu)" },
  { action: "ask", pattern: "git push * -f", comment: "Ask before git force push (trailing -f)" },
  { action: "ask", pattern: "git push * -f *", comment: "Ask before git force push (bundled/split -f)" },
  { action: "ask", pattern: "git push +*", comment: "Ask before git force-push (+refspec)" },
  { action: "ask", pattern: "git push * +*", comment: "Ask before git force-push (+refspec)" },
  { action: "ask", pattern: "git push *--mirror*", comment: "Ask before git push --mirror" },
  { action: "ask", pattern: "git push *--delete*", comment: "Ask before git push --delete" },
  { action: "ask", pattern: "git push -d *", comment: "Ask before git push -d" },
  { action: "ask", pattern: "git push * -d *", comment: "Ask before git push (bundled/split -d)" },
  { action: "ask", pattern: "git push * -d", comment: "Ask before git push (trailing -d)" },
  { action: "ask", pattern: "git push *--prune*", comment: "Ask before git push --prune" },
  { action: "ask", pattern: "git push :*", comment: "Ask before git push ref deletion (:ref)" },
  { action: "ask", pattern: "git push * :*", comment: "Ask before git push ref deletion (remote :ref)" },
  { action: "ask", pattern: "git -c*", comment: "Ask before git -c inline config override" },
  { action: "ask", pattern: "git --config-env*", comment: "Ask before git --config-env override" },
  { action: "ask", pattern: "git --exec-path*", comment: "Ask before git --exec-path override" },
  { action: "ask", pattern: "git checkout -- *", comment: "Ask before discarding changes in the working tree" },
  { action: "ask", pattern: "git checkout .*", comment: "Ask before discarding changes in the working tree" },
  { action: "ask", pattern: "git checkout :*", comment: "Ask before discarding changes in the working tree" },
  { action: "ask", pattern: "git restore *--worktree*", comment: "Ask before discarding changes in the working tree" },
  { action: "ask", pattern: "doctl * delete*", comment: "Ask before deleting DigitalOcean resources" },
  { action: "ask", pattern: "doctl * rm", comment: "Ask before deleting DigitalOcean resources (short name)" },
  { action: "ask", pattern: "doctl * rm *", comment: "Ask before deleting DigitalOcean resources (short name)" },
  { action: "ask", pattern: "doctl * del", comment: "Ask before deleting DigitalOcean resources (short name)" },
  { action: "ask", pattern: "doctl * del *", comment: "Ask before deleting DigitalOcean resources (short name)" },
  { action: "ask", pattern: "doctl * d", comment: "Ask before deleting DigitalOcean resources (short name)" },
  { action: "ask", pattern: "doctl * d *", comment: "Ask before deleting DigitalOcean resources (short name)" },
  { action: "ask", pattern: "doctl registry * d[tm] *", comment: "Ask before deleting DigitalOcean resources (short name)" },
  { action: "ask", pattern: "terraform destroy*", comment: "Ask before terraform destroy" },
  { action: "ask", pattern: "terraform apply *-destroy*", comment: "Ask before terraform apply -destroy" },
  { action: "ask", pattern: "kubectl delete*", comment: "Ask before deleting Kubernetes resources" },
  { action: "ask", pattern: "gh repo delete*", comment: "Ask before deleting GitHub repositories" },
  { action: "ask", pattern: "dd *", comment: "Ask before raw disk write (dd)" },
  { action: "ask", pattern: "mkfs*", comment: "Ask before formatting filesystems (mkfs)" },
  { action: "ask", pattern: "mke2fs*", comment: "Ask before formatting filesystems (mke2fs)" },
]);

function defaultEsc(s) {
  return String(s ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;");
}

function defaultEscAttr(s) {
  return defaultEsc(s).replace(/"/g, "&quot;").replace(/'/g, "&#39;");
}

// Characters that show nothing, look like a plain space or change the order of
// the text around them. Line breaks and tabs are shown as they are. For the part of a file
// write that the card leaves out, the server looks (hiddenChar in internal/model): its Unicode
// tables are older, so it also counts characters that are new in Unicode as hidden.
const HIDDEN_CHAR = /[^\P{C}\n\t]|[\p{Zl}\p{Zp}\p{Default_Ignorable_Code_Point}\u2800]|[^\P{Zs} ]/u;
const HIDDEN_CHARS = new RegExp(HIDDEN_CHAR.source, "gu");

export function hasHiddenChars(text) {
  return HIDDEN_CHAR.test(String(text ?? ""));
}

function hiddenCharName(ch) {
  const hex = ch.codePointAt(0).toString(16).toUpperCase();
  return hex.length > 4 ? `\\u{${hex}}` : `\\u${hex.padStart(4, "0")}`;
}

// visibleText writes hidden characters as \u202E and the like.
export function visibleText(text) {
  return String(text ?? "").replace(HIDDEN_CHARS, hiddenCharName);
}

// visibleHTML is visibleText as HTML, with those characters marked, so that they
// cannot be taken for a \u202E that was typed as such.
export function visibleHTML(text, esc = defaultEsc) {
  const s = String(text ?? "");
  let out = "";
  let last = 0;
  for (const m of s.matchAll(HIDDEN_CHARS)) {
    out += esc(s.slice(last, m.index)) + `<span class="hidden-char">${hiddenCharName(m[0])}</span>`;
    last = m.index + m[0].length;
  }
  return out + esc(s.slice(last));
}

// oneLineHTML shows a path, or another text that is one line: a line break and a tab are
// codes too, as the gate writes them in its reason, and so is a space at either end. Spaces
// inside stay as they are; the style keeps each of them.
export function oneLineHTML(text, esc = defaultEsc) {
  const code = (s) => `<span class="hidden-char">${s}</span>`;
  return String(text ?? "")
    .split(/(\n|\t|^ +| +$)/)
    .map((s) => (s === "\n" ? code("\\n") : s === "\t" ? code("\\t") : /^ +$/.test(s) ? code("\\u0020").repeat(s.length) : visibleHTML(s, esc)))
    .join("");
}

const hidesInLine = (text) => hasHiddenChars(text) || /[\n\t]|^ | $/.test(String(text ?? ""));

// renderRestoreWarningsHTML is the box with the warnings of a restored backup, in
// the server's order: the one about the approval mode comes first. title is for a
// box that says something else of a restore.
export function renderRestoreWarningsHTML(warnings, { esc = defaultEsc, title } = {}) {
  const n = warnings.length;
  return `<div class="restore-warnings-head"><strong>${title ? visibleHTML(title, esc) : `Backup restored, with ${n === 1 ? "a warning" : `${n} warnings`}`}</strong>
    <button type="button" class="btn small ghost">Close</button></div>
    <ul tabindex="0" aria-label="${title ? "About the restored backup" : "Warnings of the restored backup"}">${warnings.map((w) => `<li dir="ltr">${visibleHTML(w, esc)}</li>`).join("")}</ul>`;
}

// reasonHTML shows why the gate asks. parts tell the gate's own words from those of
// the command, which stand in boxes. Without parts (an approval stored by an older
// version) nobody can tell, so all of it stands in a box.
export function reasonHTML(parts, text, esc = defaultEsc) {
  const box = (s) => `<code class="mono approval-text reason-word" dir="ltr">${oneLineHTML(s, esc)}</code>`;
  if (!Array.isArray(parts) || !parts.length) return text ? box(text) : "";
  return parts.map((p) => (p && p.command ? box(p.text) : visibleHTML(p && p.text, esc))).join("");
}

// renderTestedCommandsHTML lists the commands that the "Test a Command" box found in a
// text, as typed. (command.quoted, the words as the gate read them, is for a server
// that does not send command.typed.)
export function renderTestedCommandsHTML(evaluations, typed, esc = defaultEsc) {
  if (!Array.isArray(evaluations) || !evaluations.length) return "";
  const text = ({ command }) => (evaluations.length === 1 && typed) || (command && (command.typed || command.quoted)) || "";
  return `<ul class="pod-ba-test-evals">${evaluations
    .map(
      (ev) =>
        `<li><code class="mono approval-text reason-word" dir="ltr">${visibleHTML(text(ev), esc)}</code> → <strong>${esc(ev.action)}</strong> <span class="muted">(${reasonHTML(ev.reason_parts, ev.reason, esc)})</span></li>`
    )
    .join("")}</ul>`;
}

const HIDDEN_CHARS_WARNING = "⚠ Contains hidden characters. They are shown as codes like \\u202E.";

// Rules that earlier starter presets had. The tar, rsync and ssh ones only make
// ordinary commands ask, because the gate reads those options itself. The rm ones
// have narrower successors.
const RETIRED_PRESET_RULES = new Map([
  ...["rsync -e *", "rsync * -e *", "rsync *-e*", "rsync *--rsh*", "tar *--checkpoint-action*", "tar *--to-command*", "ssh *-o*ProxyCommand*", "ssh *ProxyCommand=*"].map((p) => [p, []]),
  ["rm *..*", ["rm *../*", "rm *..", "rm *.. *"]],
  ["rm *--recursive*", ["rm --recursive*", "rm * --recursive*"]],
  ["rm *--force*", ["rm --force*", "rm * --force*"]],
]);
const LEGACY_ALWAYS_ALLOW_COMMENT = "Added via Approve and always allow";

// retiredRuleInfo tells what is outdated about a saved rule, or returns null.
export function retiredRuleInfo(rule) {
  const action = String((rule && rule.action) || "ask").toLowerCase();
  const pattern = String((rule && rule.pattern) || "").trim();
  if (action === "allow") {
    if (String((rule && rule.comment) || "").trim() !== LEGACY_ALWAYS_ALLOW_COMMENT) return null;
    return {
      note: "Not used any more: it was stored without the quotes of the approved command, so it could allow another one. Approve that command again to get an exact rule.",
      replacement: [],
    };
  }
  const successors = RETIRED_PRESET_RULES.get(pattern);
  if (!successors) return null;
  return {
    note: successors.length
      ? `No longer in the starter preset, which now has ${successors.join(", ")} instead. This one also asks for names like ./*.log.`
      : "No longer in the starter preset. The gate checks these options itself, and this rule makes ordinary commands ask.",
    replacement: STARTER_BASH_APPROVAL_RULES.filter((r) => successors.includes(r.pattern)).map((r) => ({ ...r })),
  };
}

// Beginnings of commands that write files or start a program the gate does not see,
// so that only an exact rule covers them (writerCommandNames in Go, compared by a
// test).
export const WRITER_COMMANDS = Object.freeze([
  "7z", "7za", "7zr", "7zz", "ar", "babeljs", "bdftopcf", "bsdcpio", "bsdtar", "bsdunzip", "bunzip2", "bzexe", "bzip2", "bzip2recover", "c_rehash", "captoinfo", "cargo install", "cp", "cpio", "cpp",
  "csplit", "dd", "debconf-copydb", "dpkg", "dpkg-deb", "dpkg-distaddfile", "dpkg-divert", "dpkg-genbuildinfo", "dpkg-genchanges", "dpkg-gencontrol", "dpkg-gensymbols", "dpkg-mergechangelogs",
  "dpkg-name", "dpkg-shlibdeps", "dpkg-source", "dpkg-split", "ed", "elfedit", "enc2xs", "fallocate", "ffmpeg", "ffprobe", "file-rename", "fonttosfnt", "gcc-ranlib", "gcov", "gcov-tool", "gcp",
  "gcsplit", "gdd", "gencat", "gh alias", "gh config set", "gh ext", "gh extension", "gh extensions", "gh gist clone", "gh release download", "gh repo clone", "gh run download", "ginstall", "gio",
  "git clone", "git init", "git submodule", "git worktree", "glink", "gln", "gmv", "go install", "gpatch", "gpgtar", "gsplit", "gtar", "gtee", "gtruncate", "gunzip", "gzexe", "gzip",
  "h2ph", "h2xs", "handlebars", "hardlink", "helpztags", "htdbm", "htdigest", "htpasswd", "httxt2dbm", "hub clone", "hub init", "hub submodule", "hub worktree", "iconvconfig", "infotocap", "install",
  "json5", "kubectl cp", "ldconfig", "lesskey", "libnetcfg", "link", "ln", "localedef", "lz4", "lz4c", "lz4cat", "lzma", "mkfontdir", "mkfontscale", "mv", "objcopy", "p7zip", "pacote", "patch",
  "pax", "pigz", "pl2pm", "pod2html", "pod2man", "pod2text", "pod2usage", "podchecker", "prename", "ptar", "ptargrep", "ptx", "py3clean", "py3compile", "pygettext", "pzstd", "qt-faststart", "ranlib",
  "rclone", "rcp", "rename", "rename.ul", "rpcgen", "rsync", "rsync-ssl", "rtmon", "savelog", "scp", "sftp", "split", "split-logfile", "sponge", "ssh-keygen", "streamzip", "strip", "systemd-creds",
  "tar", "tee", "terser", "tic", "truncate", "ucf", "ucfr", "ucs2any", "uncompress", "unlz4", "unlzma", "unpigz", "unrar", "unxz", "unzip", "unzstd", "update-alternatives", "update-mime-database",
  "wcurl", "wget", "wget2", "xkbcomp", "xkbprint", "xsubpp", "xz", "zforce", "zic", "zip", "zipcloak", "zipnote", "zipsplit", "znew", "zstd", "zstdcat", "zstdmt",
]);

// Programs of which only some forms do that (formCommandNames in Go, compared by a
// test).
export const FORM_COMMANDS = Object.freeze([
  "ab", "apt", "apt-get", "bzless", "cargo", "crontab", "curl", "docker", "eslint", "fd", "fdfind", "file", "fsnotifywait", "gprof", "gshuf", "gsort", "guniq", "iconv",
  "inotifywait", "ip", "journalctl", "kubectl", "less", "lz4less", "lzless", "npm", "openssl", "pager", "pnpm", "podman", "podman-remote", "rg", "setterm", "shuf", "sort", "sqlite3", "ss",
  "tree", "uniq", "xxd", "xzless", "yarn", "yq", "zless", "zstdless", "zstless",
]);

// Options that make a form of these programs one of those (formOptions in Go,
// compared by a test).
export const FORM_OPTIONS = Object.freeze({
  "ab": "-e -g",
  "cargo": "--config",
  "eslint": "-o --fix --output-file",
  "fd": "-x -X --exec --exec-batch",
  "fdfind": "-x -X --exec --exec-batch",
  "file": "-C --compile",
  "fsnotifywait": "-o --outfile",
  "gprof": "-s --sum",
  "inotifywait": "-o --outfile",
  "journalctl": "--cursor-file --rotate --vacuum-size --vacuum-time --vacuum-files",
  "openssl": "-out --out -reqout --reqout -respout --respout -keyout --keyout -sess_out --sess_out -keylogfile --keylogfile -writerand --writerand -CAcreateserial --CAcreateserial -CAserial --CAserial -certsout --certsout -certout --certout -cacertsout --cacertsout -extracertsout --extracertsout -chainout --chainout -srvcertout --srvcertout -new --new -x509 --x509 -precert --precert -secret --secret -config --config -engine --engine -msgfile --msgfile -provider-path --provider-path -CA --CA -provider --provider",
  "rg": "--pre --pre-glob --hostname-bin",
  "setterm": "-dump --dump -append --append",
  "ss": "-D -K --diag --kill",
  "tree": "-o -R --output",
  "yq": "-i -s --inplace --in-place --split-exp --split-exp-file",
});

// The other way around: a form of these programs is one of those unless its options
// and its first words are listed (formReads in Go, compared by a test).
export const FORM_READS = Object.freeze({
  "apt": {"flags": "-a --all-versions -q -qq --quiet -n --names-only -f --full --installed --upgradable --upgradeable --manual-installed --no-all-versions -i --important --recurse -v --version -h --help", "subs": "list search show policy depends rdepends madison help", "values": "-t --target-release"},
  "apt-get": {"flags": "-a --all-versions -q -qq --quiet -n --names-only -f --full --installed --upgradable --upgradeable --manual-installed --no-all-versions -i --important --recurse -v --version -h --help", "subs": "indextargets help", "values": "-t --target-release"},
  "bzless": {"words": "^(?:--?|-[aeEFgGiIJKLmMnNqQrRsSVwWX]+|-[bhjxyz]-?[0-9]+|--(?:chop-long-lines|help|ignore-case|line-numbers|no-init|no-lessopen|quit-at-eof|quit-if-one-screen|squeeze-blank-lines|status-column|use-color|version|wordwrap)|\\+\\+?(?:[0-9]+[gG%]?|[GF]))$"},
  "docker": {"flags": "-D --debug -v --version --help", "letters": "adfilnpqstv", "options": "--help --all --filter --format --last --latest --no-trunc --quiet --size --sort --noheading --pod --digests --history --type --follow --since --until --tail --timestamps --details --names --stream --no-stream --no-reset --interval --limit --human --time --timeout --signal --ignore --force --volumes --link --depend --no-prune --all-tags --platform --driver --subnet --gateway --ip-range --internal --attachable --ipv6 --label --alias --ip --verbose --no-resolve --raw", "own": {"config inspect": "--pretty", "history": "-H", "image history": "-H", "image list": "--tree", "image ls": "--tree", "images": "--tree", "node inspect": "--pretty", "service inspect": "--pretty", "service logs": "--no-task-ids"}, "paths": "help, version, info, events, search, ps, images, logs, inspect, pull, stop, restart, kill, pause, unpause, wait, rm, rmi, tag, rename, top, stats, port, diff, history, container ls, container list, container ps, container logs, container inspect, container stop, container restart, container kill, container pause, container unpause, container wait, container rm, container rename, container top, container stats, container port, container diff, container prune, image ls, image list, image inspect, image history, image pull, image rm, image tag, image prune, network ls, network list, network inspect, network create, network connect, network disconnect, network rm, network prune, volume ls, volume list, volume inspect, volume create, volume rm, volume prune, system df, system info, system events, system prune, secret ls, secret inspect, push, image push, builder prune, context ls, context list, context show, context inspect, manifest inspect, plugin ls, plugin list, plugin inspect, service ls, service list, service ps, service logs, service inspect, stack ls, stack list, stack ps, stack services, node ls, node list, node ps, node inspect, config ls, config list, config inspect, container remove, image remove, network remove, volume remove, secret list, checkpoint ls, checkpoint list, buildx ls, buildx du, buildx version", "values": "-l --log-level"},
  "ip": {"actions": "show list lst sh ls help get", "flags": "-4 -6 -s -stats -statistics -d -details -j -json -p -pretty -o -oneline -br -brief -c -color -h -human -r -resolve -t -timestamp -V -Version --version -help", "subs": "a ad addr address l link r ro rou route ru rule n neigh neighbor neighbour maddr mroute tunnel tunnels netns help", "values": ""},
  "less": {"words": "^(?:--?|-[aeEFgGiIJKLmMnNqQrRsSVwWX]+|-[bhjxyz]-?[0-9]+|--(?:chop-long-lines|help|ignore-case|line-numbers|no-init|no-lessopen|quit-at-eof|quit-if-one-screen|squeeze-blank-lines|status-column|use-color|version|wordwrap)|\\+\\+?(?:[0-9]+[gG%]?|[GF]))$"},
  "lz4less": {"words": "^(?:--?|-[aeEFgGiIJKLmMnNqQrRsSVwWX]+|-[bhjxyz]-?[0-9]+|--(?:chop-long-lines|help|ignore-case|line-numbers|no-init|no-lessopen|quit-at-eof|quit-if-one-screen|squeeze-blank-lines|status-column|use-color|version|wordwrap)|\\+\\+?(?:[0-9]+[gG%]?|[GF]))$"},
  "lzless": {"words": "^(?:--?|-[aeEFgGiIJKLmMnNqQrRsSVwWX]+|-[bhjxyz]-?[0-9]+|--(?:chop-long-lines|help|ignore-case|line-numbers|no-init|no-lessopen|quit-at-eof|quit-if-one-screen|squeeze-blank-lines|status-column|use-color|version|wordwrap)|\\+\\+?(?:[0-9]+[gG%]?|[GF]))$"},
  "openssl": {"flags": "-help --help -version --version -v", "letters": "", "options": "", "paths": "help, version, list, info, errstr, ciphers, speed, prime, rand, passwd, asn1parse, x509, req, crl, crl2pkcs7, pkcs7, pkcs8, pkcs12, verify, ocsp, sess_id, s_client, s_time, storeutl, pkey, pkeyparam, pkeyutl, rsa, rsautl, dsa, dsaparam, dhparam, ec, ecparam, genpkey, genrsa, gendsa, dgst, mac, md5, sha1, sha224, sha256, sha384, sha512, sha3-256, sha3-512, enc, base64, aes-128-cbc, aes-256-cbc", "values": ""},
  "pager": {"words": "^(?:--?|-[aeEFgGiIJKLmMnNqQrRsSVwWX]+|-[bhjxyz]-?[0-9]+|--(?:chop-long-lines|help|ignore-case|line-numbers|no-init|no-lessopen|quit-at-eof|quit-if-one-screen|squeeze-blank-lines|status-column|use-color|version|wordwrap)|\\+\\+?(?:[0-9]+[gG%]?|[GF]))$"},
  "podman": {"flags": "-v --version --help", "letters": "adfilnpqstv", "options": "--help --all --filter --format --last --latest --no-trunc --quiet --size --sort --noheading --pod --digests --history --type --follow --since --until --tail --timestamps --details --names --stream --no-stream --no-reset --interval --limit --human --time --timeout --signal --ignore --force --volumes --link --depend --no-prune --all-tags --platform --driver --subnet --gateway --ip-range --internal --attachable --ipv6 --label --alias --ip --verbose --no-resolve --raw", "paths": "help, version, info, events, search, ps, images, logs, inspect, pull, stop, restart, kill, pause, unpause, wait, rm, rmi, tag, rename, top, stats, port, diff, history, container ls, container list, container ps, container logs, container inspect, container stop, container restart, container kill, container pause, container unpause, container wait, container rm, container rename, container top, container stats, container port, container diff, container prune, image ls, image list, image inspect, image history, image pull, image rm, image tag, image prune, network ls, network list, network inspect, network create, network connect, network disconnect, network rm, network prune, volume ls, volume list, volume inspect, volume create, volume rm, volume prune, system df, system info, system events, system prune, secret ls, secret inspect, container exists, image exists, network exists, volume exists, pod ps, pod ls, pod list, pod inspect, pod exists, pod logs, pod top, pod stats, pod stop, pod kill, pod pause, pod unpause, pod rm, pod prune, machine ls, machine list, machine info, machine inspect", "values": "--log-level"},
  "podman-remote": {"flags": "-v --version --help", "letters": "adfilnpqstv", "options": "--help --all --filter --format --last --latest --no-trunc --quiet --size --sort --noheading --pod --digests --history --type --follow --since --until --tail --timestamps --details --names --stream --no-stream --no-reset --interval --limit --human --time --timeout --signal --ignore --force --volumes --link --depend --no-prune --all-tags --platform --driver --subnet --gateway --ip-range --internal --attachable --ipv6 --label --alias --ip --verbose --no-resolve --raw", "paths": "help, version, info, events, search, ps, images, logs, inspect, pull, stop, restart, kill, pause, unpause, wait, rm, rmi, tag, rename, top, stats, port, diff, history, container ls, container list, container ps, container logs, container inspect, container stop, container restart, container kill, container pause, container unpause, container wait, container rm, container rename, container top, container stats, container port, container diff, container prune, image ls, image list, image inspect, image history, image pull, image rm, image tag, image prune, network ls, network list, network inspect, network create, network connect, network disconnect, network rm, network prune, volume ls, volume list, volume inspect, volume create, volume rm, volume prune, system df, system info, system events, system prune, secret ls, secret inspect, container exists, image exists, network exists, volume exists, pod ps, pod ls, pod list, pod inspect, pod exists, pod logs, pod top, pod stats, pod stop, pod kill, pod pause, pod unpause, pod rm, pod prune, machine ls, machine list, machine info, machine inspect", "values": "--log-level"},
  "sqlite3": {"flags": "-ascii --ascii -bail --bail -batch --batch -box --box -column --column -csv --csv -echo --echo -header --header -noheader --noheader -help --help -html --html -ifexists --ifexists -json --json -line --line -list --list -markdown --markdown -nofollow --nofollow -noinit --noinit -quote --quote -readonly --readonly -safe --safe -stats --stats -table --table -tabs --tabs -version --version", "subs": "", "values": ""},
  "xzless": {"words": "^(?:--?|-[aeEFgGiIJKLmMnNqQrRsSVwWX]+|-[bhjxyz]-?[0-9]+|--(?:chop-long-lines|help|ignore-case|line-numbers|no-init|no-lessopen|quit-at-eof|quit-if-one-screen|squeeze-blank-lines|status-column|use-color|version|wordwrap)|\\+\\+?(?:[0-9]+[gG%]?|[GF]))$"},
  "zless": {"words": "^(?:--?|-[aeEFgGiIJKLmMnNqQrRsSVwWX]+|-[bhjxyz]-?[0-9]+|--(?:chop-long-lines|help|ignore-case|line-numbers|no-init|no-lessopen|quit-at-eof|quit-if-one-screen|squeeze-blank-lines|status-column|use-color|version|wordwrap)|\\+\\+?(?:[0-9]+[gG%]?|[GF]))$"},
  "zstdless": {"words": "^(?:--?|-[aeEFgGiIJKLmMnNqQrRsSVwWX]+|-[bhjxyz]-?[0-9]+|--(?:chop-long-lines|help|ignore-case|line-numbers|no-init|no-lessopen|quit-at-eof|quit-if-one-screen|squeeze-blank-lines|status-column|use-color|version|wordwrap)|\\+\\+?(?:[0-9]+[gG%]?|[GF]))$"},
  "zstless": {"words": "^(?:--?|-[aeEFgGiIJKLmMnNqQrRsSVwWX]+|-[bhjxyz]-?[0-9]+|--(?:chop-long-lines|help|ignore-case|line-numbers|no-init|no-lessopen|quit-at-eof|quit-if-one-screen|squeeze-blank-lines|status-column|use-color|version|wordwrap)|\\+\\+?(?:[0-9]+[gG%]?|[GF]))$"},
});

// Commands that ask in every form, so that no rule can allow them: a program, or one
// with a subcommand (alwaysAskCommands in Go, compared by a test).
export const ALWAYS_ASK_COMMANDS = Object.freeze([
  ".", "Xvfb", "aarch64", "add-shell", "addgroup", "adduser", "agetty", "alias", "apt-cdrom", "arborist", "arch-chroot", "arm64", "armv7l", "armv8l", "arpd", "ash", "awk", "babeljs-7-node",
  "babeljs-node", "bash", "bashbug", "bg", "bind", "blkdiscard", "blkzone", "blockdev", "break", "bridge", "builtin", "bundle e", "bundle ex", "bundle exe", "bundle exec", "bundler e", "bundler ex",
  "bundler exe", "bundler exec", "bunx", "busctl", "busybox", "bwrap", "caller", "capsh", "catatonit", "chage", "chcon", "chcpu", "chfn", "chgpasswd", "chmem", "choom", "chpasswd", "chroot", "chrt",
  "chsh", "command", "compgen", "complete", "compopt", "continue", "corepack", "coresched", "coreutils", "cpan", "csh", "dash", "dbus-launch", "dbus-run-session", "dcb", "deb-systemd-helper",
  "deb-systemd-invoke", "debconf", "debconf-apt-progress", "debconf-communicate", "debconf-set-selections", "declare", "delgroup", "deluser", "deno", "devlink", "diff3", "direnv exec", "dirmngr",
  "dirs", "disown", "doas", "dotnet exec", "dpkg-architecture --command", "dpkg-architecture -c", "dpkg-buildpackage", "dpkg-buildtree", "dpkg-maintscript-helper", "dpkg-preconfigure",
  "dpkg-reconfigure", "dpkg-statoverride", "dpkg-trigger", "dumb-init", "editor", "enable", "env", "eval", "ex", "exec", "expiry", "faillock", "fakechroot", "fakeroot", "faketime", "fc",
  "fcgistarter", "fg", "fish", "flock", "fsck", "fsfreeze", "fstab-decode", "fstrim", "fusermount", "fusermount3", "gawk", "gawkbug", "gchroot", "gdb", "genl", "genv", "getopts", "getty", "gnice",
  "gnohup", "gocryptfs", "gocryptfs-xray", "gosu", "gp-archive", "gp-collect-app", "gp-display-html", "gp-display-src", "gp-display-text", "gpasswd", "gpg", "gpg-agent", "gpg-connect-agent", "gpgconf", "gpgsm",
  "gprofng", "gprofng-archive", "gprofng-collect-app", "gprofng-display-html", "gprofng-display-src", "gprofng-display-text", "groupadd", "groupdel", "groupmod", "grpck", "grpconv", "grpunconv",
  "gstdbuf", "gtime", "gtimeout", "gxargs", "gyp", "hash", "help", "history", "hostnamectl", "htcacheclean", "i386", "i486", "i586", "i686", "igawk", "installkernel", "instmodsh", "invoke-rc.d",
  "ionice", "istanbul", "jobs", "kernel-install", "kill", "killall5", "ksh", "ld.so", "ldattach", "let", "linux32", "linux64", "local", "localectl", "login", "loginctl", "logout", "losetup",
  "lto-dump", "ltrace", "make-first-existing-target", "mapfile", "mawk", "mise edit", "mise en", "mise exec", "mise tool-stub", "mise w", "mise watch", "mise x", "mkfs", "mkhomedir_helper", "mksh",
  "mkswap", "mount", "mount.fuse", "mount.fuse3", "nano", "nawk", "networkctl", "newgrp", "newusers", "nft", "nice", "node-gyp", "nohup", "npm-arborist", "npx", "nsenter", "nsupdate", "numactl",
  "nvim", "nyc", "pam-auth-update", "pam_namespace_helper", "pam_timestamp_check", "parallel", "partx", "passwd", "pdb", "pdm run", "perf", "perlbug", "perldoc", "perlthanks", "pico", "pinentry",
  "pinentry-curses", "pipesz", "pipx run", "pivot_root", "pkexec", "pnpx", "podman unshare", "podman-remote unshare", "poetry run", "poetry shell", "popd", "prlimit", "proot", "prove", "pushd",
  "pwck", "pwconv", "pwhistory_helper", "pwunconv", "pydoc", "ratchet-chromium", "rbash", "rdma", "read", "readarray", "readonly", "readprofile", "remove-shell", "rmt", "rmt-tar", "rnano",
  "rotatelogs", "rrsync", "rtcwake", "run-parts", "run0", "runcon", "runuser", "rustup run", "rview", "scalar", "script", "scriptlive", "sdiff", "select-editor", "sensible-browser",
  "sensible-editor", "sensible-pager", "sensible-terminal", "service", "set", "setarch", "setcap", "setpriv", "setsid", "sg", "sh", "shadowconfig", "shift", "shopt", "socat", "socat-broker.sh",
  "socat-chain.sh", "socat-mux.sh", "source", "ssh-add", "ssh-agent", "ssh-argv0", "ssh-copy-id", "sshd", "start-stop-daemon", "stdbuf", "strace", "su", "su-exec", "sudo", "sulogin", "suspend",
  "swaplabel", "swapoff", "swapon", "switch_root", "sysctl", "systemctl", "systemd-cat", "systemd-confext", "systemd-firstboot", "systemd-inhibit", "systemd-machine-id-setup", "systemd-mount",
  "systemd-notify", "systemd-run", "systemd-socket-activate", "systemd-stdio-bridge", "systemd-sysext", "systemd-sysusers", "systemd-tmpfiles", "systemd-tty-ask-password-agent", "systemd-umount",
  "tape", "taskset", "tc", "tcsh", "time", "timedatectl", "timeout", "times", "tini", "tini-static", "tipc", "tmux", "toybox", "trap", "type", "typeset", "uclampset", "ulimit", "umask", "umount",
  "unalias", "uname26", "unbuffer", "unix_chkpwd", "unix_update", "unset", "unshare", "unzipsfx", "update-ca-certificates", "update-fonts-alias", "update-fonts-dir", "update-fonts-scale",
  "update-passwd", "update-rc.d", "update-shells", "useradd", "userdel", "usermod", "uv run", "uv tool run", "uv tool uvx", "uv uvx", "uvx", "valgrind", "varlinkctl", "vdpa", "vi", "view", "vigr",
  "vim", "vim.tiny", "vipw", "wait", "watch", "wipefs", "x86_64", "xargs", "xkbevd", "xvfb-run", "zramctl", "zsh",
]);

// Other names of programs (programAliases in Go, compared by a test like all the
// tables below: TestTablesParityWithWeb says what they must be).
export const PROGRAM_ALIASES = Object.freeze({
  "bundler": "bundle", "gchmod": "chmod", "gchroot": "chroot", "gcp": "cp", "gcsplit": "csplit", "gdd": "dd", "genv": "env", "gfind": "find", "ginstall": "install", "glink": "link", "gln": "ln",
  "gmv": "mv", "gnice": "nice", "gnohup": "nohup", "gpatch": "patch", "grm": "rm", "gshuf": "shuf", "gsort": "sort", "gsplit": "split", "gstdbuf": "stdbuf", "gtar": "tar", "gtee": "tee",
  "gtime": "time", "gtimeout": "timeout", "gtouch": "touch", "gtruncate": "truncate", "guniq": "uniq", "gxargs": "xargs", "hub": "git", "podman-remote": "podman", "ptar": "tar",
  "rsync-ssl": "rsync", "slogin": "ssh", "wget2": "wget",
});

// The options that the gate knows of the programs it reads option by option: without a
// value, with one, and with one that can only be joined. The other fields say what else
// it asks for; optionsAsk reads them. A git command that is not here always asks.
export const OPTION_TABLES = Object.freeze({
  "curl": {"none": "-s --silent -S --show-error -L --location -f --fail -I --head -i --include -v --verbose --version --help", "value": "-o --output -X --request -H --header -d --data -w --write-out", "check": "--write-out -w"},
  "git add": {"none": "-A --all -n --dry-run -v --verbose"},
  "git blame": {"none": "-w", "value": "-L"},
  "git branch": {"none": "-a --all -r --remotes -v --verbose -l --list --show-current --no-color", "needs": "-l --list"},
  "git checkout": {"none": "-q --quiet", "value": "-b"},
  "git clone": {"none": "-q --quiet -v --verbose", "strict": true, "repo": true},
  "git commit": {"none": "-a --all -q --quiet", "value": "-m --message"},
  "git config": {"none": "--get --get-all -l --list --global --local --system"},
  "git describe": {"none": "--tags --always", "optional": "--dirty --abbrev"},
  "git diff": {"none": "--staged --cached --shortstat --numstat --name-only --name-status -w --check --no-color", "optional": "--stat -U --unified -M"},
  "git fetch": {"none": "--all --dry-run -q --quiet -v --verbose", "strict": true, "repo": true},
  "git grep": {"none": "-n --line-number -i --ignore-case -l --files-with-matches -c --count -w --word-regexp -v --invert-match -E --extended-regexp -F --fixed-strings", "value": "-e"},
  "git log": {"none": "--oneline --name-only --name-status -p --patch --graph --no-color --all --reverse --no-merges --first-parent --follow", "value": "-n --max-count --grep --author --since --until -S", "optional": "--stat --decorate --format --pretty", "countDash": true},
  "git ls-files": {"none": "-c --cached -m --modified -d --deleted -o --others --exclude-standard"},
  "git ls-remote": {"none": "--heads --tags -q --quiet", "strict": true, "repo": true},
  "git pull": {"none": "--rebase -q --quiet -v --verbose", "strict": true, "repo": true},
  "git push": {"none": "-u --set-upstream -n --dry-run -q --quiet -v --verbose -f --force --force-if-includes -d --delete --mirror --prune", "optional": "--force-with-lease", "strict": true, "repo": true},
  "git remote": {"none": "-v --verbose", "noOperands": true},
  "git remote get-url": {"none": "--all --push", "strict": true, "repo": true},
  "git remote show": {"strict": true, "repo": true},
  "git restore": {"none": "-S --staged -W --worktree", "value": "--source"},
  "git rev-parse": {"none": "--verify --show-toplevel --git-dir --is-inside-work-tree", "optional": "--short --abbrev-ref"},
  "git show": {"none": "--name-only --name-status --oneline -s --no-patch --no-color", "optional": "--stat --format --pretty"},
  "git stash": {"noOperands": true},
  "git stash list": {"none": "--oneline", "noOperands": true},
  "git stash pop": {"none": "-q --quiet"},
  "git stash push": {"none": "-q --quiet", "value": "-m --message"},
  "git stash show": {"none": "-p --patch --name-only", "optional": "--stat"},
  "git status": {"none": "-s --short -b --branch", "optional": "--porcelain"},
  "git switch": {"none": "-q --quiet", "value": "-c --create"},
  "git tag": {"none": "-l --list", "value": "--sort", "optional": "-n", "needs": "-l --list"},
  "git worktree list": {"none": "--porcelain -v --verbose", "noOperands": true},
  "rsync": {"none": "-a --archive -v --verbose -z --compress -n --dry-run -q --quiet --progress --stats --version --help", "value": "--exclude", "strict": true},
  "scp": {"none": "-r -q -v", "strict": true},
  "sftp": {"none": "-q -v", "strict": true},
  "ssh": {"none": "-q -v -V", "value": "-p", "strict": true, "stopAfter": 2},
  "tar": {"none": "-c --create -x --extract -t --list -v --verbose -z --gzip --version --help", "value": "-f --file -C --directory --strip-components", "legacyFirst": true},
  "wget": {"none": "-q --quiet -c --continue -S --server-response --spider --version --help", "value": "-O --output-document -P --directory-prefix"},
});

// The same for the options in front of the subcommand.
export const GLOBAL_OPTIONS = Object.freeze({
  "doctl": {"value": "--context -o --output"},
  "git": {"none": "-P --no-pager", "value": "-C"},
  "kubectl": {"value": "-n --namespace --context --cluster"},
  "terraform": {"optional": "-chdir"},
});

// The options and subcommands of npm, pnpm and yarn. Any other one asks.
export const COMMAND_TABLES = Object.freeze({
  "npm": {"flags": "-s --silent -q --quiet -d --verbose -f --force -g --global --offline --prefer-offline --no-audit --no-fund --no-progress --no-color --legacy-peer-deps --if-present --json -ws --workspaces --include-workspace-root -v --version -h --help -D --save-dev -P --save-prod -O --save-optional -E --save-exact -S --save --no-save --production --package-lock-only --no-package-lock --ignore-scripts --dry-run --strict-peer-deps --foreground-scripts --no-git-tag-version -a --all -l --long -p --parseable -y --yes", "scripts": "", "subs": "test t tst run run-script start stop restart rum urn i in ins inst insta instal install isnt isnta isntal isntall add ci ic clean-install install-clean isntall-clean it install-test cit un unlink remove rm r uninstall up upgrade update udpate link ln ls list la ll explain why query outdated view info show v search s se find audit fund prune dedupe ddp rebuild rb pack publish version verison diff doctor ping root prefix whoami sbom help get", "values": "-C --prefix -w --workspace --loglevel --registry --omit --include --depth --tag --access --audit-level -m --message"},
  "pnpm": {"flags": "-r --recursive -s --silent -w --workspace-root --offline --prefer-offline --frozen-lockfile --no-frozen-lockfile -v --version -h --help -D --save-dev -P --save-prod -O --save-optional -E --save-exact --prod --dev --no-optional --ignore-scripts --if-present --parallel --stream --no-bail -L --latest -g --global --json --long --parseable --dry-run", "scripts": "test start stop restart build dev lint", "subs": "test t tst run run-script start stop restart build dev lint install i add remove rm un uninstall update up upgrade list ls ll la outdated audit why licenses prune dedupe rebuild rb link ln unlink store pack publish fetch import help", "values": "-C --dir -F --filter --depth --registry --tag --access"},
  "yarn": {"flags": "-s --silent --offline --prefer-offline --frozen-lockfile --immutable -v --version -h --help -D --dev -P --peer -O --optional -E --exact -T --tilde -C --caret --production --ignore-scripts --json --latest --check-files --non-interactive --no-progress --verbose -A --all", "scripts": "test start stop restart build dev lint", "subs": "test t tst run run-script start stop restart build dev lint install add remove upgrade up list info outdated audit why licenses dedupe link unlink pack publish version help", "values": "--cwd --pattern --depth --registry --tag --access"},
});

// Programs that run only as INTERPRETER FILE; those withCommands need a file with a dot
// or a slash in its name.
export const INTERPRETERS = Object.freeze({
  "all": "python python2 python3 pypy pypy3 node nodejs js bun perl ruby php lua luajit", "withCommands": "bun js node nodejs",
});

// Every other SCHEME:// in the address of a repository runs a program.
export const GIT_URL_SCHEMES = Object.freeze([
  "file", "git", "git+ssh", "http", "https", "ssh", "ssh+git",
]);

// Subcommands that change the settings of later commands. An exact rule covers them, one
// with a wildcard does not. Behind those of config the words in reads (or one name) only
// show something, and so do those of some in some of their forms.
export const SETTINGS_COMMANDS = Object.freeze({
  "asdf": {"writes": "set, global, local, plugin add, plugin update, plugin-add, plugin-update"},
  "aws": {"config": "configure", "reads": "list get list-profiles help", "flags": "--debug --no-paginate --no-verify-ssl --no-sign-request --no-cli-pager", "values": "--profile --region --output --query --endpoint-url --color --ca-bundle --cli-read-timeout --cli-connect-timeout --cli-binary-format"},
  "bundle": {"writes": "pl i, pl in, pl ins, pl inst, pl insta, pl instal, pl install, plu i, plu in, plu ins, plu inst, plu insta, plu instal, plu install, plug i, plug in, plug ins, plug inst, plug insta, plug instal, plug install, plugi i, plugi in, plugi ins, plugi inst, plugi insta, plugi instal, plugi install, plugin i, plugin in, plugin ins, plugin inst, plugin insta, plugin instal, plugin install", "config": "co, con, conf, confi, config", "reads": "list get", "name": true, "flags": "--local --global --parseable --no-color -V --verbose", "values": "-r --retry", "help": "-h --help"},
  "composer": {"config": "con, conf, confi, config, g con, g conf, g confi, g config, gl con, gl conf, gl confi, gl config, glo con, glo conf, glo confi, glo config, glob con, glob conf, glob confi, glob config, globa con, globa conf, globa confi, globa config, global con, global conf, global confi, global config", "name": true, "flags": "-q --quiet -v -vv -vvv --verbose -n --no-interaction --ansi --no-ansi --no-plugins --no-scripts --no-cache --profile -l --list -g --global --absolute --source", "values": "-d --working-dir -f --file", "help": "-h --help"},
  "direnv": {"writes": "allow, permit, grant, edit"},
  "gem": {"config": "so, sou, sour, sourc, source, sources", "flags": "-l --list", "help": "-h --help"},
  "gh": {"writes": "auth setup-git, auth login", "help": "--help"},
  "go": {"writes": "env", "some": "env"},
  "helm": {"writes": "plugin install, plugin add", "help": "-h --help"},
  "mise": {"writes": "use, u, unuse, rm, remove, set, ev, env-vars, unset, trust, untrust, link, ln, global, local, l, generate, gen, g, bootstrap, bs, dotfiles, dot, sync, implode, vars, plugins install, plugins i, plugins a, plugins add, plugins link, plugins ln, plugins update, plugins up, plugins upgrade, plugin install, plugin i, plugin a, plugin add, plugin link, plugin ln, plugin update, plugin up, plugin upgrade, plugin-list install, plugin-list i, plugin-list a, plugin-list add, plugin-list link, plugin-list ln, plugin-list update, plugin-list up, plugin-list upgrade, p install, p i, p a, p add, p link, p ln, p update, p up, p upgrade, tasks add, tasks edit, tasks set, tasks rm, tasks remove, task add, task edit, task set, task rm, task remove, t add, t edit, t set, t rm, t remove, backends switch, backend switch, backend-list switch, b switch, installs select, packslip forget", "bare": "set ev env-vars global local l vars", "some": "use u unuse rm remove trust vars", "config": "config, cfg, toml, settings, alias, aliases, a, tool-alias, shell-alias", "reads": "ls list get explain help", "name": true, "flags": "-q --quiet -v --verbose -y --yes --debug --trace --raw --locked --silent -J --json --no-header --truncate --no-truncate --tracked-configs -a --all -l --local -T --toml --json-extended", "values": "-C --cd -E --env -j --jobs --log-level -p --tool", "help": "-h --help"},
  "pdm": {"writes": "plugin add, self add", "config": "config", "name": true, "flags": "-l --local -q --quiet -v --verbose", "help": "-h --help"},
  "pip": {"config": "config", "reads": "list get debug", "flags": "--user --global --site -v --verbose -q --quiet --isolated --no-input --no-color", "help": "-h --help"},
  "poetry": {"writes": "self add", "config": "config", "name": true, "flags": "-q --quiet -v -vv -vvv --verbose -n --no-interaction --ansi --no-ansi --no-plugins --no-cache --list --local", "values": "-C --directory -P --project", "help": "-h --help"},
  "rustup": {"writes": "default, set, override set, override add, override unset, override remove, toolchain link", "bare": "default", "help": "-h --help"},
});

// ruleStart returns the text of an allow rule in front of its first wildcard, or
// null when it has none (all of its text with whole set). Variables and redirections in front are left out, quotes
// are removed, and a space inside a word becomes "_".
function ruleStart(pattern, whole = false) {
  let start = "";
  let word = "";
  let inWord = false;
  let quoted = false;
  let skip = false; // the word names the file of a redirection
  const finish = () => {
    if (inWord && !skip && (start || !/^[A-Za-z_][A-Za-z0-9_]*=/.test(word))) start += `${word} `;
    if (inWord) skip = false;
    word = "";
    inWord = quoted = false;
  };
  const p = Array.from(pattern);
  for (let i = 0; i < p.length; i++) {
    const c = p[i];
    if (/\s/.test(c)) {
      finish();
    } else if (c === "<" || c === ">" || (c === "&" && p[i + 1] === ">")) {
      if (!quoted && /^\d+$/.test(word)) inWord = false;
      finish();
      while (/[<>&|]/.test(p[i + 1] || "")) i++;
      skip = true;
    } else if (c === "*" || c === "?" || (c === "[" && p.indexOf("]", i + 2) > 0)) {
      if (!skip) return start + word;
      inWord = true;
    } else {
      inWord = true;
      const close = c === "'" || c === '"' ? p.indexOf(c, i + 1) : -1;
      if (close > 0) {
        quoted = true;
        word += p.slice(i + 1, close).join("").replace(/\s/g, "_");
        i = close;
      } else if (c === "\\" && i + 1 < p.length) {
        quoted = true;
        word += /\s/.test(p[++i]) ? "_" : p[i];
      } else {
        word += c;
      }
    }
  }
  finish();
  return whole ? start : null;
}

// OTHER_SPELLINGS is otherSpellings in Go, compared by a test.
export const OTHER_SPELLINGS = Object.freeze([
  "^[a-z0-9_]+(?:-[a-z0-9_]+)*-(?:gnu|musl|elf|eabi|android|mingw|cygwin|darwin|uclibc)[a-z0-9_]*-(.+)$",
  "^llvm-(.+)$",
  "^(.+)(?:[.](?:distrib|real|orig|basic|nox|tiny|gtk[0-9]*|athena|dpkg-[a-z]+)|-(?:dbg|debug))$",
  "^(.+)-[0-9][0-9.]*$",
  "^(.*[^-.0-9])[-.]?[0-9][0-9.]*$",
]);
// VERSIONED_INTERPRETER is versionedInterpreter in Go, compared by a test.
export const VERSIONED_INTERPRETER = Object.freeze("^(python|python2|python3|pypy|pypy3|node|nodejs|js|bun|perl|ruby|php|lua|luajit|awk|gawk|mawk|nawk|deno|cpan)[-.]?[0-9].*$");
const versionedInterpreter = new RegExp(VERSIONED_INTERPRETER);
const otherSpellings = OTHER_SPELLINGS.map((s) => new RegExp(s));

// usualProgramName leaves out a target, a variant and a version, like usualName in Go.
const listedNames = new Set([...WRITER_COMMANDS, ...FORM_COMMANDS, ...ALWAYS_ASK_COMMANDS, ...INTERPRETERS.all.split(" "), ...[PROGRAM_ALIASES, OPTION_TABLES, GLOBAL_OPTIONS, COMMAND_TABLES, SETTINGS_COMMANDS].flatMap(Object.keys)].map((c) => c.split(" ")[0]));
function usualProgramName(name) {
  const names = [name];
  for (let i = 0; i < names.length; i++) {
    if (listedNames.has(names[i])) return names[i];
    for (const spelling of otherSpellings) {
      const m = spelling.exec(names[i]);
      if (m && !names.includes(m[1])) names.push(m[1]);
    }
    const m = name.endsWith("-config") ? null : versionedInterpreter.exec(names[i]);
    if (m && !names.includes(m[1])) names.push(m[1]);
  }
  return /^(.+-)?ar(-[0-9][0-9.]*)?$/.test(name) ? "ar" : name;
}

const hasWord = (list, word) => word !== "" && (list || "").split(" ").includes(word);

// repositoryAsks is like repositoryReason in Go: NAME:: and an unknown SCHEME:// run a
// program.
function repositoryAsks(address) {
  const m = /^([a-z0-9][a-z0-9+.-]*):(:|\/\/)/i.exec(address);
  return m !== null && (m[2] === ":" || !GIT_URL_SCHEMES.includes(m[1]));
}

// The readers below return how many of the words decide that a command asks, whatever
// stands behind them, or null when it can run. ends says that nothing stands behind.

// optionsAsk is checkOptionAllowList in Go.
function optionsAsk(table, args, ends) {
  const seen = new Set();
  let operands = 0;
  const anyOperandAsks = () => Boolean(table.noOperands || (table.needs && !table.needs.split(" ").some((o) => seen.has(o))));
  const operandAsks = (word) => {
    const first = operands++ === 0;
    if (table.strict && word.startsWith("-")) return true;
    if (table.repo && first && repositoryAsks(word)) return true;
    return anyOperandAsks();
  };
  // Only curl has options whose value counts: a format can name a file (curlWriteOutReason).
  const valueAsks = (option, value) => hasWord(table.check, option) && /^@|output\{/i.test(value);
  const nextAsks = (option, i) => (i < args.length ? /^-./.test(args[i]) || valueAsks(option, args[i]) : ends);
  const stopped = () => table.stopAfter && operands >= table.stopAfter;
  for (let i = 0; i < args.length; i++) {
    const a = args[i];
    if (a === "--") {
      if (table.stopAfter && operands > 0) return null;
      for (i++; i < args.length && !stopped(); i++) if (operandAsks(args[i])) return i + 1;
      return !ends && anyOperandAsks() ? i : null; // the word behind it
    }
    if (table.legacyFirst && i === 0 && a !== "" && !a.startsWith("-")) {
      const letters = [...a];
      if (letters.some((c) => !hasWord(table.none, `-${c}`) && !hasWord(table.value, `-${c}`))) return 1;
      for (const c of letters.filter((l) => hasWord(table.value, `-${l}`))) {
        if (nextAsks(`-${c}`, ++i)) return Math.min(i + 1, args.length);
      }
    } else if (!a.startsWith("-") || a === "-") {
      if (operandAsks(a)) return i + 1;
      if (stopped()) return null;
    } else if (table.countDash && /^-[0-9]+$/.test(a)) {
      continue;
    } else if (a.startsWith("--")) {
      const option = a.split("=")[0];
      const joined = option !== a;
      seen.add(option);
      if (hasWord(table.value, option)) {
        if (joined ? valueAsks(option, a.slice(option.length + 1)) : nextAsks(option, ++i)) return Math.min(i + 1, args.length);
      } else if (!hasWord(table.optional, option) && (joined || !hasWord(table.none, option))) {
        return i + 1;
      }
    } else {
      const letters = [...a.slice(1)];
      for (let at = 0; at < letters.length; at++) {
        const option = `-${letters[at]}`;
        seen.add(option);
        if (hasWord(table.none, option)) continue;
        if (hasWord(table.value, option)) {
          const value = letters.slice(at + 1).join("");
          if (value ? valueAsks(option, value) : nextAsks(option, ++i)) return Math.min(i + 1, args.length);
        } else if (!hasWord(table.optional, option)) {
          return i + 1;
        }
        break;
      }
    }
  }
  return null;
}

// globalOptionsAsk is normalizeCLIGlobalFlags in Go. at is the place of the subcommand.
function globalOptionsAsk(table, args, ends) {
  let i = 0;
  for (; i < args.length && /^-./.test(args[i]); i++) {
    const option = args[i].split("=")[0];
    if (option !== args[i]) {
      if (!hasWord(table.value, option) && !hasWord(table.optional, option)) return { asks: i + 1 };
    } else if (hasWord(table.value, option)) {
      if (++i < args.length ? args[i].startsWith("-") : ends) return { asks: Math.min(i + 1, args.length) };
    } else if (!hasWord(table.none, option)) {
      return { asks: i + 1 };
    }
  }
  return { asks: null, at: i };
}

// gitAsks is checkGitPostSubcommand in Go, for the words from the subcommand on.
function gitAsks(args, ends) {
  if (!args.length) return null;
  const [sub, ...rest] = args;
  const actions = Object.keys(OPTION_TABLES).filter((k) => k.startsWith(`git ${sub} `));
  const bare = Object.hasOwn(OPTION_TABLES, `git ${sub}`) ? OPTION_TABLES[`git ${sub}`] : null;
  if (!bare && !actions.length) return 1;
  if (actions.length && rest.length && !rest[0].startsWith("-")) {
    if (!actions.includes(`git ${sub} ${rest[0]}`)) return 2;
    const n = optionsAsk(OPTION_TABLES[`git ${sub} ${rest[0]}`], rest.slice(1), ends);
    return n === null ? null : n + 2;
  }
  if (!bare) return rest.length ? 2 : ends ? 1 : null;
  const n = optionsAsk(bare, rest, ends) ?? (sub === "config" ? gitConfigAsks(rest, ends) : null);
  return n === null ? null : n + 1;
}

// gitCutWordAsks reports whether git asks for every word that begins with cut, the word a
// wildcard stands in: git reb*, git stash dr*, git branch -d*, git tag v*.
function gitCutWordAsks(args, cut) {
  const { at } = globalOptionsAsk(GLOBAL_OPTIONS.git, args, false);
  if (cut === "" || cut === "-" || at > args.length) return false; // "-" can become --
  const path = args.slice(at);
  const isOption = cut.startsWith("-");
  const known = Object.keys(OPTION_TABLES).filter((k) => k.startsWith(["git", ...path, ""].join(" ")));
  if (!isOption && path.length < 2 && known.length) return !known.some((k) => k.startsWith(["git", ...path, cut].join(" ")));
  if (!path.length) return false;
  // What the readers say of an operand or of unknown letters stays true of a longer word.
  // Only an option can become another one that they know.
  const table = OPTION_TABLES[`git ${path.slice(0, 2).join(" ")}`] || OPTION_TABLES[`git ${path[0]}`] || {};
  const words = [table.none, table.value, table.optional].flatMap((list) => (list || "").split(" ")).filter((o) => isOption && o.startsWith(cut));
  return [cut, ...words].every((word) => [true, false].every((ends) => gitAsks([...path, word], ends) !== null));
}

// gitConfigAsks is checkGitConfigShape in Go: it runs with one --get NAME or --list, and
// the options first.
function gitConfigAsks(args, ends) {
  let reads = 0;
  let lists = 0;
  let i = 0;
  for (; i < args.length && args[i].startsWith("-"); i++) {
    if (["--get", "--get-all"].includes(args[i])) reads++;
    else if (["--list", "-l"].includes(args[i])) lists++;
    else if (!["--global", "--local", "--system"].includes(args[i])) return i + 1;
    if (reads + lists > 1) return i + 1;
  }
  const names = args.length - i;
  if (names === 0) return ends && !lists ? args.length : null;
  return reads === 1 && names === 1 && ends ? null : i + 1;
}

// packageCommandAsks is commandTable.read in Go.
function packageCommandAsks(table, args) {
  let sub = "";
  let script = false;
  let dashes = false;
  let behindOption = false;
  for (let i = 0; i < args.length; i++) {
    const a = args[i];
    if (a === "--" && !dashes) {
      dashes = true;
      behindOption = false;
      continue;
    }
    if (/^-./.test(a) || (a === "-" && dashes)) {
      if (dashes) continue; // only an exact rule covers it: needsExactRule
      const option = a.split("=")[0];
      if (hasWord(table.values, option)) {
        if (option === a && ++i < args.length && args[i].startsWith("-")) return i + 1;
      } else if (!hasWord(table.flags, a)) {
        return i + 1;
      }
      behindOption = true;
      continue;
    }
    if (behindOption && ["true", "false", "null"].includes(a)) return i + 1;
    behindOption = false;
    if (sub === "") {
      if (!hasWord(table.subs, a)) return i + 1;
      sub = a;
    } else if (["run", "run-script", "rum", "urn"].includes(sub) && !script) {
      script = true;
      if (a === "env" || (table.scripts && !hasWord(table.scripts, a))) return i + 1;
    }
  }
  return null;
}

// wordsAsk asks the reader of a program.
function wordsAsk(prog, args, ends) {
  const [first] = args;
  if (/^git-./.test(prog)) return 0;
  if (["exit", "return"].includes(prog)) return args.length && (!/^[0-9]+$/.test(first) || args.length > 1 || !ends) ? 1 : null;
  if (prog === "printf") return args.length ? (first.startsWith("-") ? 1 : null) : ends ? 0 : null;
  const info = ends && args.length === 1 && ["--version", "-V", "--help"].includes(first);
  if (hasWord(INTERPRETERS.all, prog)) {
    if (!args.length) return ends ? 0 : null;
    return !info && (first === "" || first.startsWith("-") || (hasWord(INTERPRETERS.withCommands, prog) && !/[./]/.test(first))) ? 1 : null;
  }
  if (Object.hasOwn(COMMAND_TABLES, prog)) return packageCommandAsks(COMMAND_TABLES[prog], args);
  if (Object.hasOwn(GLOBAL_OPTIONS, prog) && !info) {
    const { asks, at } = globalOptionsAsk(GLOBAL_OPTIONS[prog], args, ends);
    if (asks !== null || prog !== "git") return asks;
    const n = gitAsks(args.slice(at), ends);
    return n === null ? null : n + at;
  }
  return Object.hasOwn(OPTION_TABLES, prog) ? optionsAsk(OPTION_TABLES[prog], args, ends) : null;
}

// alwaysAsks returns the part of an allow rule that makes every command it matches
// ask, or "": "X alone" when more words behind X could make it run. Only whole
// words count: "pipx run*" also matches "pipx runpip". When
// in doubt it returns "", because a missing mark does less harm than a wrong one.
// Nobody reads the words of sed and find here, nor the tests of test and [.
function alwaysAsks(pattern) {
  const words = (ruleStart(pattern, true) ?? "").split(" ");
  const cut = words.pop(); // what stands directly in front of the first wildcard
  if (!words.length) return "";
  const prog = usualProgramName(words[0].replace(/^.*\//, ""));
  const args = words.slice(1);
  for (const command of ALWAYS_ASK_COMMANDS) {
    const [name, ...path] = command.split(" ");
    if (name !== prog) continue;
    if (!path.length) return prog;
    if (reachesSubcommand(args, path)) return command;
  }
  const usual = PROGRAM_ALIASES[prog] || prog;
  const n = wordsAsk(usual, args, ruleStart(pattern) === null);
  if (n === null) return usual === "git" && gitCutWordAsks(args, cut) ? `${[prog, ...args, cut].join(" ")}*` : "";
  const what = [prog, ...args.slice(0, n)].map((w) => w || "''").join(" ");
  if (wordsAsk(usual, args.slice(0, n), true) === null) return `${what} with more words behind it`; // git stash -- runs alone
  return wordsAsk(usual, args, false) === null ? `${what} alone` : what; // python3 a.py runs
}

// reachesSubcommand is like the function of that name in Go: true when the words have
// the subcommand, false when no word behind them can make it so, null when one can.
function reachesSubcommand(args, path) {
  let at = 0;
  let options = false;
  for (const a of args) {
    if (a === path[at]) at++;
    else if (/^-./.test(a)) options = true;
    else if (!options && a !== "" && a !== "-") return false;
    if (at === path.length) return true;
  }
  return null;
}

// noEffectRuleNote explains an allow rule that can only match commands which ask
// in any case.
export function noEffectRuleNote(rule) {
  if (String((rule && rule.action) || "ask").toLowerCase() !== "allow" || retiredRuleInfo(rule)) return null;
  const what = alwaysAsks(String((rule && rule.pattern) || ""));
  return what ? `Has no effect: ${visibleText(what)} always asks, and no rule can allow it.` : null;
}

const FILE_TOOLS = ["write_file", "edit_file"];

// ruleQuote reads '...', "..." or $'...' at p[i], as parseRuleQuote in Go does.
function ruleQuote(p, i) {
  let text = "";
  if (p[i] === "'") {
    const end = p.indexOf("'", i + 1);
    return end < 0 ? null : { text: p.slice(i + 1, end).join(""), end };
  }
  if (p[i] === '"') {
    for (let j = i + 1; j < p.length; j++) {
      if (p[j] === "\\" && j + 1 < p.length && '\\"$`'.includes(p[j + 1])) j++;
      else if (p[j] === '"') return { text, end: j };
      text += p[j];
    }
    return null;
  }
  if (p[i + 1] !== "'") return null;
  for (let j = i + 2; j < p.length; j++) {
    if (p[j] === "'") return { text, end: j };
    if (p[j] !== "\\" || j + 1 >= p.length) {
      text += p[j];
      continue;
    }
    j++;
    const n = { u: 4, U: 8 }[p[j]];
    if (n) {
      const hex = p.slice(j + 1, j + 1 + n).join("");
      const code = /^[0-9a-fA-F]+$/.test(hex) ? parseInt(hex, 16) : -1;
      if (j + n >= p.length || code < 0 || code > 0x10ffff || (code >= 0xd800 && code <= 0xdfff)) return null;
      text += String.fromCodePoint(code);
      j += n;
    } else {
      text += { n: "\n", t: "\t" }[p[j]] || p[j];
    }
  }
  return null;
}

// fixedRuleWords returns the words of a rule that is nothing but fixed words, or null.
function fixedRuleWords(pattern) {
  const p = Array.from(pattern);
  const words = [];
  let word = null;
  for (let i = 0; i < p.length; i++) {
    const c = p[i];
    if (/[\p{White_Space}]/u.test(c)) {
      if (word !== null) words.push(word);
      word = null;
      continue;
    }
    if (c === "*" || c === "?" || c === "<" || c === ">" || (c === "&" && p[i + 1] === ">")) return null;
    if (c === "[" && classEnds(p, i)) return null;
    if (c === "~" && word === null && (i + 1 === p.length || p[i + 1] === "/" || /[\p{White_Space}]/u.test(p[i + 1]))) return null;
    const quote = c === "'" || c === '"' || c === "$" ? ruleQuote(p, i) : null;
    if (quote) {
      word = (word || "") + quote.text;
      i = quote.end;
    } else if (c === "\\" && i + 1 < p.length) {
      word = (word || "") + p[++i];
    } else {
      word = (word || "") + c;
    }
  }
  if (word !== null) words.push(word);
  return words;
}

// classEnds is parseGlobClass in Go: whether the [ at p[i] has its ].
function classEnds(p, i) {
  let j = i + 1;
  if (p[j] === "!" || p[j] === "^") j++;
  for (let first = true; j < p.length; j++, first = false) {
    if (p[j] === "]" && !first) return true;
    if (p[j] === "\\" && j + 1 < p.length) j++;
    if (j + 2 < p.length && p[j + 1] === "-" && p[j + 2] !== "]") {
      j += 2;
      if (p[j] === "\\" && j + 1 < p.length) j++;
    }
  }
  return false;
}

// fileRuleNote says what a rule means that names write_file or edit_file; the first is as
// parseFileRule in Go.
export function fileRuleNote(rule) {
  if (retiredRuleInfo(rule)) return null;
  const pattern = String((rule && rule.pattern) || "");
  const words = fixedRuleWords(pattern);
  const start = (ruleStart(pattern, true) || "").split(" ")[0];
  const tool = words && FILE_TOOLS.includes(words[0]) ? words[0] : FILE_TOOLS.find((t) => start === t);
  if (!tool) return null;
  if (String((rule && rule.action) || "ask").toLowerCase() !== "allow") {
    return `Has no effect on the tool ${tool}: it asks for the files that the gate protects and for no others, whatever the Ask rules are.`;
  }
  if (words && words.length === 2 && words[0] === tool && words[1].startsWith("/workspace/") && words[1].split("/").slice(1).every((c) => c !== "" && c !== "." && c !== "..")) {
    return `Lets the tool ${tool} write this file without asking, whatever it writes. It does not count for commands or for the other file tool.`;
  }
  return `Has no effect on the tool ${tool}: a rule for it has to be the name of the tool and the whole path of one file, from /workspace on, without wildcards.`;
}

// hasUnlistedOption is like subcommandForms.reads in Go.
function hasUnlistedOption(read, sub, args) {
  if (!read.options) return false;
  const own = read.own && Object.hasOwn(read.own, sub) ? read.own[sub].split(" ") : []; // of this subcommand only
  const options = [...read.options.split(" "), ...own];
  const bundle = new RegExp(`^-[${read.letters}${own.filter((o) => o.length === 2).map((o) => o[1]).join("")}]+([0-9=]|$)`);
  return args.some((a) => a.length > 1 && a.startsWith("-") && !(a.startsWith("--") ? options.includes(a.split("=")[0]) : bundle.test(a)));
}

// listedSubcommand says of the words behind docker, podman and openssl whether their
// subcommand is on the list (true), is not (false), or is not complete (null). Like
// subcommandForms.unlisted in Go.
function listedSubcommand(read, args) {
  const has = (list, word) => word !== "" && list.split(" ").includes(word);
  let i = 0;
  for (; i < args.length && args[i].startsWith("-"); i++) {
    const option = args[i].split("=")[0];
    if (has(read.values, option)) {
      if (option === args[i]) i++;
    } else if (!has(read.flags, args[i])) {
      return false;
    }
  }
  if (i >= args.length) return null;
  const paths = read.paths.split(", ");
  if (paths.includes(args[i])) return !hasUnlistedOption(read, args[i], args.slice(i + 1));
  if (args[i] === "" || !paths.some((p) => p.startsWith(`${args[i]} `))) return false;
  return i + 1 < args.length ? paths.includes(`${args[i]} ${args[i + 1]}`) && !hasUnlistedOption(read, `${args[i]} ${args[i + 1]}`, args.slice(i + 2)) : null;
}

// needsExactRule reports whether every command that begins with these words is a form
// that only an exact rule covers. When in doubt it returns false.
function needsExactRule(prog, args) {
  if (Object.hasOwn(FORM_OPTIONS, prog)) {
    const options = FORM_OPTIONS[prog].split(" ");
    const end = prog === "cargo" ? args.indexOf("--") : -1;
    if ((end < 0 ? args : args.slice(0, end)).some((a) => options.includes(a.split("=")[0]))) return true;
  }
  if (["npm", "pnpm", "yarn"].includes(prog)) {
    const end = args.indexOf("--");
    return end >= 0 && args.slice(end + 1).some((a) => a.startsWith("-"));
  }
  if (!Object.hasOwn(FORM_READS, prog)) return false;
  const read = FORM_READS[prog];
  if (read.words) return args.some((a) => /^[-+]/.test(a) && !new RegExp(read.words).test(a));
  if (read.paths) return listedSubcommand(read, args) === false;
  const has = (list, word) => list.split(" ").includes(word);
  for (let i = 0; i < args.length; i++) {
    const option = args[i].split("=")[0];
    if (args[i] === "--" && prog.startsWith("apt")) return false;
    if (!args[i].startsWith("-")) {
      if (!read.subs) continue;
      if (!has(read.subs, args[i])) return true;
      return Boolean(read.actions && args[i] !== "help" && i + 1 < args.length && !has(read.actions, args[i + 1]));
    }
    if (has(read.values, option)) {
      if (option === args[i]) i++;
    } else if (!has(read.flags, args[i])) {
      return true;
    }
  }
  return false;
}

const settingsPrograms = [...Object.keys(SETTINGS_COMMANDS), ...Object.keys(PROGRAM_ALIASES).filter((a) => Object.hasOwn(SETTINGS_COMMANDS, PROGRAM_ALIASES[a]))];

// settingsNoteName says whether a rule that begins with these words matches a command
// that changes settings (changesSettings in Go): null for no, or what to call the
// command, and whether all the rule matches are such. partial is what stands directly in
// front of the wildcard.
function settingsNoteName(prog, args, partial) {
  const name = PROGRAM_ALIASES[prog] || prog;
  if (!Object.hasOwn(SETTINGS_COMMANDS, name)) return null;
  const c = SETTINGS_COMMANDS[name];
  let words = args.map((a) => (a.startsWith("-") ? a : a.toLowerCase()));
  if (name === "rustup") {
    if (words[0]?.startsWith("+")) words = words.slice(1);
    else if (!words.length && partial.startsWith("+")) return { name: prog, all: false };
  }
  let found = null;
  for (const [subs, changes] of [[c.writes, settingsWritten], [c.config, settingsConfigured]]) {
    for (const sub of subs ? subs.split(", ") : []) {
      const path = sub.split(" ");
      const reaches = reachesSubcommand(words, path);
      if (reaches) {
        // Any of the words that can be the subcommand counts, as in Go.
        if (words.some((w, i) => w === path.at(-1) && changes(c, sub, words.slice(i + 1)))) return { name: `${prog} ${sub}`, all: true };
        found = found && found.name !== prog ? found : { name: `${prog} ${sub}`, all: false };
      } else if (reaches === null && !found && wordCanBecome(words, path, partial.toLowerCase())) {
        found = { name: prog, all: false };
      }
    }
  }
  return found;
}

// wordCanBecome: the last word, of which only the beginning is known, can be the next one
// of path or one in front of it.
function wordCanBecome(words, path, partial) {
  if (partial === "" || partial.startsWith("-") || words.some((w) => /^-./.test(w))) return true;
  return path[words.filter((w) => w !== "" && w !== "-").length].startsWith(partial);
}

// settingsWritten: a command with these words behind the subcommand changes settings,
// whatever else stands there.
function settingsWritten(c, sub, rest) {
  if (hasWord(c.some, sub)) return false;
  return rest.length ? !hasWord(c.help, rest[0]) : !c.help && !hasWord(c.bare, sub);
}

// settingsConfigured is the same for config: onlyReads in Go is false.
function settingsConfigured(c, sub, rest) {
  if (hasWord(c.help, rest[0] || "")) return false;
  if (rest.length === 1 && !rest[0].startsWith("-")) return false; // --help can follow
  if (rest.length > 1 && !rest[0].startsWith("-") && hasWord(c.help, rest[1])) return false;
  let names = 0;
  for (let i = 0; i < rest.length; i++) {
    const option = rest[i].split("=")[0];
    if (names === 0 && hasWord(c.reads, rest[i])) return false;
    if (rest[i].startsWith("-")) {
      if (hasWord(c.values, option)) {
        if (option === rest[i] && ++i < rest.length && rest[i].startsWith("-")) return true;
      } else if (!hasWord(c.flags, option)) {
        return true;
      }
    } else if (!c.name || names > 0 || rest[i].includes("=")) {
      return true;
    } else {
      names++;
    }
  }
  return false;
}

// A program's name can have a target in front and an ending behind (OTHER_SPELLINGS):
// x86_64-linux-gnu-ar, cp.real. These find a wildcard inside such a part.
const TARGET_START = /^(?:aarch64|arm|x86_64|i[3-6]86|riscv|powerpc|ppc|mips|s390|sparc|loongarch)[a-z0-9_]*(?:-[a-z0-9_-]*)?$/;
const NAME_ENDINGS = [".distrib", ".real", ".orig", ".basic", ".nox", ".tiny", ".gtk", ".athena", ".dpkg-old", "-dbg", "-debug"];

// beginsSeveralGitSubcommands reports whether the wildcard stands in the subcommand and
// more than one can follow: "git st" is for status and stash.
const gitSubcommands = [...new Set(Object.keys(OPTION_TABLES).filter((k) => k.startsWith("git ")).map((k) => k.split(" ")[1]))];
function beginsSeveralGitSubcommands(start) {
  const m = /^git ([^ ]+)$/.exec(start);
  return Boolean(m) && gitSubcommands.filter((name) => name.startsWith(m[1])).length > 1;
}

// startsListedName reports whether a name that begins with start can be one of names, in
// the gate's reading: llvm-a* is about ar, cp.r* and cp-1.2* are about cp.
function startsListedName(names, start) {
  if (otherSpellings[0].test(start) || /^llvm-./.test(start)) start = otherSpellings.slice(0, 2).reduce((s, target) => target.exec(s)?.[1] ?? s, start);
  else if (TARGET_START.test(start) || /^llvm-?$/.test(start) || ["aarch64", "x86_64"].some((name) => name.startsWith(start))) return true;
  const whole = [usualProgramName(start.replace(/[-.]?[0-9.]*$/, ""))];
  for (const ending of NAME_ENDINGS) {
    for (let n = 1; n <= ending.length; n++) {
      if (start.endsWith(ending.slice(0, n))) whole.push(usualProgramName(start.slice(0, -n)));
    }
  }
  return names.some((name) => name.startsWith(start) || whole.includes(name));
}

// The folders of a Pod's PATH outside its home (PodPathDirs in Go, compared by a test).
export const PROGRAM_FOLDERS = Object.freeze(["/usr/local/sbin/", "/usr/local/bin/", "/usr/sbin/", "/usr/bin/", "/sbin/", "/bin/"]);

// writerRuleNote explains an allow rule with a wildcard that matches commands which
// can write files or start a program: for those the gate wants a rule without
// wildcards.
export function writerRuleNote(rule) {
  if (String((rule && rule.action) || "ask").toLowerCase() !== "allow" || retiredRuleInfo(rule) || noEffectRuleNote(rule)) return null;
  let start = ruleStart(String((rule && rule.pattern) || ""));
  if (start === null) return null;
  const itself = ALWAYS_ASK_COMMANDS.includes(start) ? `Does not apply to ${start}, whatever stands behind it: that always asks, and no rule can allow it.` : "";
  if (itself && start.includes(" ")) return itself;
  const inFolder = PROGRAM_FOLDERS.some((folder) => folder.startsWith(start)); // /usr/b*
  // The gate goes by the name of the program, without its folder.
  const reaches = (name) => `${name} `.startsWith(start) || start.startsWith(`${name} `);
  start = start.replace(/^[^ ]*\//, "").replace(/^[^ ]+(?= )/, usualProgramName);
  const [prog, ...args] = start.split(" ").slice(0, -1); // without what stands directly in front of the wildcard
  // Options and empty words in front of the subcommand. For go and cargo an empty
  // word is a subcommand itself, unless an option is in front of it.
  if (!/^(go|cargo)  /.test(start)) {
    start = start
      .replace(/^(go|cargo) (?:(?:-[Ccn]|--context|--cluster|--namespace) [^ ]*(?: |$)|[-+][^ ]*(?: |$)| )+/, "$1 ") // cargo +nightly
      .replace(/^(git|hub|kubectl) (?:(?:-[Ccn]|--context|--cluster|--namespace) [^ ]*(?: |$)|-[^ ]*(?: |$)| )+/, "$1 ");
  }
  if (/^(gh|docker|podman) /.test(start)) start = start.replace(/ (?:(?:-R|--repo|-H|--host|-c|--context|--config|-l|--log-level|--connection|--url|--root) [^ ]*|-[^ ]*)(?= |$)/g, "");
  const [, ...behind] = start.split(" ");
  const settings = settingsNoteName(prog, behind.slice(0, -1), behind.at(-1) ?? "");
  const strong = "Does not apply to commands that can write files, change settings or start another program (such as cp or docker run): only an exact rule for the whole command, without wildcards, does.";
  const broad = "Covers every command that begins like this, not only the one you may have in mind. It does not apply to those that can write files, change settings or start another program (such as cp or docker run): they need an exact rule for the whole command, without wildcards. No rule can allow a command that always asks (such as npx or git stash drop).";
  const weak = (name) => `Does not apply to every form of ${name}: one that can write files, change settings or start another program needs an exact rule for the whole command, without wildcards.`;
  const begins = (name) => start.startsWith(`${name} `);
  if (!prog) {
    // The wildcard stands in the name of the program, so the rule is about no single one.
    const listed = [...WRITER_COMMANDS, ...FORM_COMMANDS, ...settingsPrograms, "gcc-ar"].map((name) => name.split(" ")[0]);
    return inFolder || /^[.]{1,2}$/.test(start) || startsListedName(listed, start) // ./cp
      ? `${itself} ${broad}`.trim()
      : itself || null;
  }
  if (WRITER_COMMANDS.some(begins) || needsExactRule(prog, args) || settings?.all) return strong;
  if (/^cargo (?:[^ -][^ ]* )*-- /.test(start)) return null; // the rest is for the program that cargo runs
  const form = FORM_COMMANDS.find(begins);
  if (form) return weak(form);
  if (settings && settings.name !== prog) return weak(settings.name);
  if (WRITER_COMMANDS.some(reaches) || beginsSeveralGitSubcommands(start)) return broad;
  const part = settings?.name || FORM_COMMANDS.find(reaches);
  return part ? weak(part) : null;
}

const ruleKey = (r) => `${String(r.action || "ask").toLowerCase()} ${String(r.pattern || "").trim()}`;

// planStarterPreset tells what loading the starter preset does to rules:
// removed are the owner's rules a replacement would drop, merged keeps them all
// and puts them above the starter rules.
export function planStarterPreset(rules) {
  const starter = STARTER_BASH_APPROVAL_RULES.map((r) => ({ ...r }));
  const known = new Set(starter.map(ruleKey));
  const removed = (rules || []).filter((r) => String(r.pattern || "").trim() && !known.has(ruleKey(r)));
  return { starter, removed, merged: [...removed.map((r) => ({ ...r })), ...starter] };
}

export function renderPresetConfirmHTML(plan, opts = {}) {
  const esc = opts.esc || defaultEsc;
  const n = plan.removed.length;
  const tooMany = plan.merged.length > MAX_BASH_APPROVAL_RULES;
  const items = plan.removed
    .map((r) => `<li><strong>${r.action === "allow" ? "Allow" : "Ask"}</strong> <code class="mono approval-text" dir="ltr">${visibleHTML(r.pattern, esc)}</code>${r.comment ? ` <span class="muted">${visibleHTML(r.comment, esc)}</span>` : ""}</li>`)
    .join("");
  return `<div class="pod-ba-preset-confirm" role="group" aria-labelledby="pod-ba-preset-title">
    <div id="pod-ba-preset-title"><strong>Replacing the list removes ${n === 1 ? "this rule" : `these ${n} rules`}:</strong></div>
    <ul>${items}</ul>
    <div class="pod-ba-rule-btns">
      <button type="button" class="btn small" data-action="pod-ba-preset-merge" ${tooMany ? "disabled" : ""}>Keep ${n === 1 ? "it" : "them"} above the starter rules</button>
      <button type="button" class="btn small danger" data-action="pod-ba-preset-replace">Remove ${n === 1 ? "it" : "them"}</button>
      <button type="button" class="btn small ghost" data-action="pod-ba-preset-cancel">Cancel</button>
    </div>
    ${tooMany ? `<div class="small muted">Keeping them would make more than ${MAX_BASH_APPROVAL_RULES} rules.</div>` : ""}
  </div>`;
}

export function normalizeBashApprovalPolicy(raw) {
  const modeRaw = raw && typeof raw.mode === "string" ? raw.mode.trim().toLowerCase() : "off";
  const mode = modeRaw === "rules" || modeRaw === "all" ? modeRaw : "off";
  let timeoutHours = DEFAULT_BASH_APPROVAL_TIMEOUT_HOURS;
  if (raw && raw.timeout_hours !== undefined && raw.timeout_hours !== null && raw.timeout_hours !== "") {
    const n = Number(raw.timeout_hours);
    if (Number.isInteger(n) && n >= 0 && n <= MAX_BASH_APPROVAL_TIMEOUT_HOURS) {
      timeoutHours = n;
    }
  }
  const rules = [];
  if (raw && Array.isArray(raw.rules)) {
    for (const r of raw.rules) {
      if (!r || typeof r !== "object") continue;
      const action = String(r.action || "").trim().toLowerCase() === "allow" ? "allow" : "ask";
      const pattern = String(r.pattern || "").trim();
      const comment = String(r.comment || "").trim();
      if (!pattern) continue;
      rules.push(comment ? { action, pattern, comment } : { action, pattern });
    }
  }
  return { mode, timeout_hours: timeoutHours, rules };
}

export function canonicalizeBashApprovalPolicyForDiff(raw) {
  return normalizeBashApprovalPolicy(raw);
}

// bashApprovalPolicyToSave is the policy that saving a Pod's settings sends, or
// undefined to leave it as it is: for a policy that was not touched. A mode the
// owner chose is always sent, also when it is the one this page knows of: the
// server can be changing it at that moment for another window.
export function bashApprovalPolicyToSave(policy, known, chosen) {
  const same = JSON.stringify(canonicalizeBashApprovalPolicyForDiff(policy)) === JSON.stringify(canonicalizeBashApprovalPolicyForDiff(known));
  return chosen || !same ? policy : undefined;
}

export function validateBashApprovalPolicyDraft(draft) {
  const modeRaw = String((draft && draft.mode) || "off").trim().toLowerCase();
  if (modeRaw !== "off" && modeRaw !== "rules" && modeRaw !== "all") {
    return { ok: false, error: `Invalid approval mode "${draft && draft.mode}".` };
  }
  const rawTimeout = draft && draft.timeout_hours !== undefined && draft.timeout_hours !== null ? String(draft.timeout_hours).trim() : "";
  let timeoutHours = DEFAULT_BASH_APPROVAL_TIMEOUT_HOURS;
  if (rawTimeout !== "") {
    if (!/^\d+$/.test(rawTimeout)) {
      return { ok: false, error: "Expiry hours must be a whole number (0 = never expire)." };
    }
    timeoutHours = parseInt(rawTimeout, 10);
    if (timeoutHours < 0 || timeoutHours > MAX_BASH_APPROVAL_TIMEOUT_HOURS) {
      return { ok: false, error: `Expiry hours must be between 0 and ${MAX_BASH_APPROVAL_TIMEOUT_HOURS}.` };
    }
  }
  const rawRules = Array.isArray(draft && draft.rules) ? draft.rules : [];
  if (rawRules.length > MAX_BASH_APPROVAL_RULES) {
    return { ok: false, error: `Too many rules (${rawRules.length}); maximum is ${MAX_BASH_APPROVAL_RULES}.` };
  }
  const rules = [];
  for (let i = 0; i < rawRules.length; i++) {
    const r = rawRules[i] || {};
    const action = String(r.action || "").trim().toLowerCase();
    const pattern = String(r.pattern || "").trim();
    const comment = String(r.comment || "").trim();
    if (!pattern && !comment) continue;
    if (action !== "ask" && action !== "allow") {
      return { ok: false, error: `Rule #${i + 1}: action must be "ask" or "allow".` };
    }
    if (!pattern) {
      return { ok: false, error: `Rule #${i + 1}: glob pattern is required.` };
    }
    if (/[\r\n\0]/.test(pattern)) {
      return { ok: false, error: `Rule #${i + 1}: pattern cannot contain newlines or control characters.` };
    }
    rules.push(comment ? { action, pattern, comment } : { action, pattern });
  }
  return {
    ok: true,
    policy: {
      mode: modeRaw,
      timeout_hours: timeoutHours,
      rules,
    },
  };
}

// Linear-time glob matcher matching internal/bashgate.MatchGlob semantics
// (* crosses / and whitespace, ? matches any single rune, [...] char classes, \ escapes).
export function matchBashGlob(pattern, text) {
  const p = Array.from(String(pattern || ""));
  const s = Array.from(String(text || ""));
  const n = s.length;
  let dp = new Uint8Array(n + 1);
  dp[0] = 1;
  let i = 0;
  while (i < p.length) {
    const next = new Uint8Array(n + 1);
    const ch = p[i];
    if (ch === "*") {
      while (i + 1 < p.length && p[i + 1] === "*") i++;
      let seen = false;
      for (let j = 0; j <= n; j++) {
        if (dp[j]) seen = true;
        if (seen) next[j] = 1;
      }
      dp = next;
      i++;
      continue;
    }
    if (ch === "?") {
      for (let j = 0; j < n; j++) {
        if (dp[j]) next[j + 1] = 1;
      }
      dp = next;
      i++;
      continue;
    }
    if (ch === "[") {
      let end = i + 1;
      if (end < p.length && (p[end] === "!" || p[end] === "^")) end++;
      if (end < p.length && p[end] === "]") end++;
      while (end < p.length && p[end] !== "]") end++;
      if (end < p.length && p[end] === "]") {
        let neg = false;
        let k = i + 1;
        if (k < end && (p[k] === "!" || p[k] === "^")) {
          neg = true;
          k++;
        }
        const matchChar = (c) => {
          let hit = false;
          for (let m = k; m < end; m++) {
            if (m + 2 < end && p[m + 1] === "-") {
              if (c >= p[m] && c <= p[m + 2]) hit = true;
              m += 2;
            } else if (c === p[m]) {
              hit = true;
            }
          }
          return neg ? !hit : hit;
        };
        for (let j = 0; j < n; j++) {
          if (dp[j] && matchChar(s[j])) next[j + 1] = 1;
        }
        dp = next;
        i = end + 1;
        continue;
      }
    }
    let lit = ch;
    if (ch === "\\" && i + 1 < p.length) {
      i++;
      lit = p[i];
    }
    for (let j = 0; j < n; j++) {
      if (dp[j] && s[j] === lit) next[j + 1] = 1;
    }
    dp = next;
    i++;
  }
  return dp[n] === 1;
}

// patternSubsumesAskRule reports whether inserting an Allow rule with
// allowPattern above askPattern would match askPattern's own pattern class
// (effectively disabling the ask rule that triggered the approval card).
export function patternSubsumesAskRule(allowPattern, askPattern) {
  const allow = String(allowPattern || "").trim();
  const ask = String(askPattern || "").trim();
  if (!allow || !ask) return false;
  if (allow === ask || allow === "*" || allow === "**") return true;
  if (matchBashGlob(allow, ask)) return true;

  // Instantiate ask's unescaped wildcards with two distinct probe strings to
  // detect broader allow patterns such as `git push *` over `git push *--force*`.
  const instantiate = (starRep, qRep) => {
    let out = "";
    for (let i = 0; i < ask.length; i++) {
      const c = ask[i];
      if (c === "\\" && i + 1 < ask.length) {
        out += ask[i + 1];
        i++;
      } else if (c === "*") {
        out += starRep;
      } else if (c === "?") {
        out += qRep;
      } else {
        out += c;
      }
    }
    return out;
  };
  const s1 = instantiate("__arg__", "x");
  const s2 = instantiate("__a__ __b__", "y");
  const s3 = instantiate("", "z");
  return matchBashGlob(allow, s1) && matchBashGlob(allow, s2) && matchBashGlob(allow, s3);
}

export function bashApprovalModeMeta(mode) {
  switch (String(mode || "off").trim().toLowerCase()) {
    case "rules":
      return {
        status: "Rules",
        pillClass: "pill warn",
        note: "Ordered glob rules (first match wins) evaluated ONLY on a small Safe Subset of Bash: plain lists/pipelines/control-flow, basic redirections, plain $VAR/${VAR}/$(...) and unquoted globs/braces as wildcards (Allow never matches wildcards; Ask matches conservatively, including abbreviated GNU long options), 12 safe builtins, positive option allow-lists for sed, find, git, tar, rsync, ssh, scp, sftp, curl, and wget, and explicit pre-subcommand tables for kubectl, terraform, and doctl. Everything outside that subset (shells, wrappers like env/sudo/xargs, awk, functions, [[ ]], arithmetic, other builtins, exec-env vars, unlisted options on checked programs, multi-command scripts running a path or interpreter) asks for approval. Programs that can copy, move, download or unpack files (such as cp, mv, tar, wget, git clone) always ask, and so do curl and sort when they write a file or have a variable or wildcard that could make them do so, unless an Allow rule without wildcards names exactly that command. Human-started turns allow other unmatched safe-subset commands; timer, webhook, and bot turns ask. The tools write_file and edit_file ask, in every turn, for a file that decides what later programs run (such as .ssh/config, .git/config, a git hook, package.json or a shell startup file); an Allow rule with the tool and the whole path lets one through. They write other files without asking.",
      };
    case "all":
      return {
        status: "All commands",
        pillClass: "pill danger",
        note: "Strongest bot-tool boundary: every bash, monitor, pod_services (start/reload/restart), and shader_view service reload/start call suspends for Pod-owner approval, showing every target service's command, cwd, and env and handing the verified config directly to the supervisor with no second file read. Allow rules are ignored in this mode. The tools write_file and edit_file ask for the same files as in Rules mode (such as .ssh/config, .git/config, a git hook, package.json or a shell startup file), but here no Allow rule lets one through; they write ordinary source and document files without asking. A startup file (bootstrap.sh, services.toml) runs at Pod start only with content the owner approved: files that exist when you turn this mode on need your approval, asked at once for a running Pod and at its next start for a sleeping one. Your own edits of these files are held at the next start too. mise reshim does not run at Pod start in this mode, so new mise tools get their shims only when an approved command runs it.",
      };
    default:
      return {
        status: "Off",
        pillClass: "pill muted",
        note: "Approval gate disabled (default). Bots execute bash and monitor commands immediately.",
      };
  }
}

export function parseBashApprovalPrompt(msg) {
  if (!msg || msg.event_type !== "bash_approval_prompt") return null;
  try {
    const p = JSON.parse(msg.content || "");
    if (!p || typeof p !== "object" || !p.id) return null;
    return p;
  } catch {
    return null;
  }
}

export function parseBashApprovalDecision(msg) {
  if (!msg || msg.event_type !== "bash_approval_decision") return null;
  try {
    const d = JSON.parse(msg.content || "");
    if (!d || typeof d !== "object" || !d.approval_id) return null;
    return d;
  } catch {
    return null;
  }
}

// The waiting approvals of a thread come with a load of the chat (pendingApprovals) and by
// events, which can overtake the load. sseApprovalIds are those of events since the last load
// was asked for, decidedApprovalIds those that were decided, which never wait again.
export function approvalArrived(thread, prompt) {
  if (thread.decidedApprovalIds && thread.decidedApprovalIds.has(prompt.id)) return;
  (thread.sseApprovalIds = thread.sseApprovalIds || new Set()).add(prompt.id);
  if (!Array.isArray(thread.pendingApprovals)) thread.pendingApprovals = [];
  if (!thread.pendingApprovals.some((x) => x && x.id === prompt.id)) thread.pendingApprovals.push(prompt);
}

export function approvalDecided(thread, id) {
  (thread.decidedApprovalIds = thread.decidedApprovalIds || new Set()).add(id);
  if (Array.isArray(thread.pendingApprovals)) thread.pendingApprovals = thread.pendingApprovals.filter((x) => x && x.id !== id);
  if (thread.sseApprovalIds) thread.sseApprovalIds.delete(id);
}

// askApprovals is called when a load is asked for, takeLoadedApprovals with its answer: that
// lacks those that came meanwhile, and can have some that were decided meanwhile.
export function askApprovals(thread) {
  thread.sseApprovalIds = new Set();
}

export function takeLoadedApprovals(thread, loaded) {
  const answer = (Array.isArray(loaded) ? loaded : []).filter((x) => x && !(thread.decidedApprovalIds && thread.decidedApprovalIds.has(x.id)));
  const newer = (thread.pendingApprovals || []).filter((x) => x && thread.sseApprovalIds && thread.sseApprovalIds.has(x.id) && !answer.some((y) => y.id === x.id));
  thread.pendingApprovals = [...answer, ...newer];
}

// Compute active approval IDs and resolved decisions from a bot thread.
// CRITICAL: unlike interviews/secrets, pending approvals are NEVER dismissed by
// a subsequent user_message; they stay active until a matching
// bash_approval_decision arrives (or server pendingApprovals no longer lists them).
export function computeBashApprovalState(thread, nowMs = Date.now()) {
  const decisionsById = new Map();
  const promptIds = new Set();
  const promptsById = new Map();

  for (const m of (thread && thread.messages) || []) {
    if (m.event_type === "bash_approval_prompt") {
      const p = parseBashApprovalPrompt(m);
      if (p) {
        promptIds.add(p.id);
        promptsById.set(p.id, p);
      }
    } else if (m.event_type === "bash_approval_decision") {
      const d = parseBashApprovalDecision(m);
      if (d) decisionsById.set(d.approval_id, d);
    }
  }

  const serverPending = Array.isArray(thread && thread.pendingApprovals) ? thread.pendingApprovals : null;
  const serverPendingIds = serverPending ? new Set(serverPending.map((p) => p && p.id).filter(Boolean)) : null;

  const activeIds = new Set();
  for (const id of promptIds) {
    if (decisionsById.has(id)) continue;
    const p = promptsById.get(id);
    if (p && p.expires_at) {
      const expMs = Date.parse(p.expires_at);
      if (Number.isFinite(expMs) && expMs <= nowMs) continue;
    }
    if (serverPendingIds && thread && thread.loaded && !serverPendingIds.has(id)) {
      // Server returned authoritative pending_approvals on load, and this prompt
      // wasn't newly appended via SSE after load: treat as resolved/cancelled.
      if (!p || !thread.sseApprovalIds || !thread.sseApprovalIds.has(id)) {
        continue;
      }
    }
    activeIds.add(id);
  }
  if (serverPending) {
    for (const p of serverPending) {
      if (p && p.id && !decisionsById.has(p.id)) {
        const expMs = p.expires_at ? Date.parse(p.expires_at) : NaN;
        if (!Number.isFinite(expMs) || expMs > nowMs) {
          activeIds.add(p.id);
        }
      }
    }
  }

  return { activeIds, decisionsById };
}

export function formatApprovalExpiry(expiresAtIso, nowMs = Date.now()) {
  if (!expiresAtIso) return "Never expires";
  const expMs = Date.parse(expiresAtIso);
  if (!Number.isFinite(expMs)) return "";
  const diffMs = expMs - nowMs;
  if (diffMs <= 0) return "Expired";
  const totalMin = Math.ceil(diffMs / 60000);
  if (totalMin < 60) return `Expires in ${totalMin}m`;
  const h = Math.floor(totalMin / 60);
  const m = totalMin % 60;
  return m > 0 ? `Expires in ${h}h ${m}m` : `Expires in ${h}h`;
}

export function formatWakeSourceBadge(wake) {
  if (!wake || typeof wake !== "object") return "unknown wake";
  if (wake.label) return wake.label;
  if (wake.human_started) {
    const via = wake.origin === "matrix" ? " via Matrix" : "";
    return wake.sender ? `user (${wake.sender}${via})` : `user${via}`;
  }
  const ev = wake.event_type || "non-human";
  if (ev === "bot_message") {
    const who = wake.sender_pod_slug ? `${wake.sender_pod_slug}/${wake.sender || "peer"}` : wake.sender || "peer";
    return wake.hop > 0 ? `bot (${who}, hop ${wake.hop}/${wake.max_hops || 12})` : `bot (${who})`;
  }
  return wake.sender ? `${ev} (${wake.sender})` : ev;
}

export function formatDecisionBadge(decision) {
  if (!decision || typeof decision !== "object") {
    return { label: "Resolved", cls: "muted", detail: "" };
  }
  const who = decision.who || "operator";
  switch (decision.verdict) {
    case "approved":
      return {
        label: `Approved by ${who}`,
        cls: "ok",
        detail: decision.always_allow_pattern ? `Added Allow rule: ${decision.always_allow_pattern}` : "",
      };
    case "denied":
      return {
        label: `Denied by ${who}`,
        cls: "danger",
        detail: decision.reason ? `Reason: ${decision.reason}` : "",
      };
    case "expired":
      return {
        label: "Expired (timed out, not approved)",
        cls: "warn",
        detail: "",
      };
    case "failed":
      return {
        label: `Approved by ${who}, but the write failed`,
        cls: "danger",
        detail: decision.reason ? `Error: ${decision.reason}` : "",
      };
    case "stopped":
      return {
        label: `Approved by ${who}, then ${decision.reason || "stopped; the file may have changed"}`,
        cls: "warn",
        detail: "",
      };
    case "cancelled":
      return {
        label: "Cancelled",
        cls: "muted",
        detail: "",
      };
    default:
      return { label: decision.verdict || "Resolved", cls: "muted", detail: "" };
  }
}

const isFilePrompt = (prompt) => FILE_TOOLS.includes(prompt && prompt.tool);

// decisionToast is the short message after a click on the card. That a write was approved
// does not say that it worked: writeFailedToast follows when it did not.
export function decisionToast(decision, tool, ruleAdded) {
  if (decision === "approve" && ruleAdded) return "Approved & allow rule added";
  return `${FILE_TOOLS.includes(tool) ? "File write" : "Command"} ${decision === "approve" ? "approved" : "denied"}`;
}

export function writeFailedToast(decision) {
  if (decision && decision.verdict === "stopped") return `The approved ${FILE_TOOLS.includes(decision.tool) ? decision.tool : "file write"} was ${decision.reason || "stopped"}`;
  if (!decision || decision.verdict !== "failed") return "";
  return `The approved ${FILE_TOOLS.includes(decision.tool) ? decision.tool : "file write"} failed: see the card`;
}

// approvedResultBadge heads the message with what became of an approved call, of which the
// server names the kind and the tool at the start.
export function approvedResultBadge(content) {
  const [, tool] = /Approved file write \([^,()]*, tool=(write_file|edit_file),/.exec(content) || [];
  if (!tool) return { label: "Approved command output", failed: false };
  const output = String(content).split(/ approved by [^\n]*:\n/)[1] || "";
  if (/^stopped; /.test(output)) return { label: `Approved ${tool} stopped`, failed: false };
  const failed = /^error: /.test(output);
  return { label: failed ? `Approved ${tool} failed` : `Approved ${tool} result`, failed };
}

// alwaysAllowUnavailableNote says why the card has no always-allow button.
export function alwaysAllowUnavailableNote(prompt) {
  if (isFilePrompt(prompt) && prompt.mode === "all") return "Always-allow is not offered: this Pod asks for all commands, and rules do not count then. Approve writes it once.";
  if (isFilePrompt(prompt)) return "Always-allow is not offered: no rule can allow this write, for the reason given above. Approve writes it once.";
  if (prompt.mode === "all") return "Always-allow is not offered: this Pod asks for all commands, and rules do not count then. Approve runs it once.";
  if (prompt.opaque) return "Always-allow is not offered: the gate cannot read this command, so no rule could allow it. Approve runs it once.";
  if (Array.isArray(prompt.trigger_commands) && new Set(prompt.trigger_commands).size > 1) {
    return "Always-allow is not offered: more than one command in it needs approval, and one rule covers only one of them. Approve runs it once.";
  }
  if (prompt.allow_pattern_exact_only && !prompt.matched_rule_pattern) {
    return "Always-allow is not offered: a command that can write files or start another program is covered by an Allow rule only when it is the whole command, and all of it is fixed text. Approve runs it once.";
  }
  return "Always-allow is not offered: part of it is not fixed text (a variable, wildcard, substitution, braces or here-document), and Allow rules only cover fixed text. Approve runs it once.";
}

// commandBlockHTML shows a whole command. It is a finished .code-block, because
// the timeline rebuilds any other <pre> from its bare text.
function commandBlockHTML(command, esc, label = "command") {
  return `<div class="code-block">
      <div class="code-block-head"><span class="code-lang">${label}</span><button type="button" class="code-copy" data-action="copy-code" title="Copy ${label} as shown" aria-label="Copy ${label} as shown">Copy</button></div>
      <pre class="bash-approval-cmd" dir="ltr" tabindex="0" aria-label="${label[0].toUpperCase()}${label.slice(1)}"><code class="approval-text" dir="ltr">${visibleHTML(command, esc)}</code></pre>
    </div>`;
}

function cutNote(n, hidden) {
  if (n === 1) return `The last character is NOT shown, and Approve covers it too.${hidden ? " It is a hidden character." : ""}`;
  return `The last ${n} characters are NOT shown, and Approve covers them too.${hidden ? " Hidden characters are among them." : ""}`;
}

// fileChangeHTML shows what write_file or edit_file would do.
function fileChangeHTML(prompt, esc) {
  const texts = Array.isArray(prompt.file_texts) ? prompt.file_texts : [];
  const labels = { content: prompt.file_append ? "text to add" : "new content", old: "old text", new: "new text" };
  const what = prompt.tool === "edit_file" ? "Replaces the old text with the new text, in every place where it stands in the file." : prompt.file_append ? "Adds this text at the end of the file." : "Replaces the whole file with this content.";
  const blocks = texts.map((t) => {
    const label = labels[t.kind] || "text";
    const text = String(t.text || "");
    const count = `${t.lines === 1 ? "1 line" : `${Number(t.lines) || 0} lines`}, ${t.chars === 1 ? "1 character" : `${Number(t.chars) || 0} characters`}`;
    let note = "";
    if (Number(t.cut) > 0) {
      note = `<div class="bash-approval-hidden-warn small" role="note">⚠ The ${label} is longer than this box: ${count}. ${cutNote(Number(t.cut), t.cut_hidden)}</div>`;
    } else if (text === "") {
      note = `<div class="bash-approval-length small muted">The ${label} is empty.</div>`;
    } else if (Number(t.lines) > 10 || Number(t.chars) > 700) {
      note = `<div class="bash-approval-length small muted">All of the ${label} is in the box: ${count}. Scroll to read all of it.</div>`;
    }
    return commandBlockHTML(text, esc, label) + note;
  });
  return `<div class="bash-approval-length small muted">${what}</div>${blocks.join("")}`;
}

export function renderBashApprovalCardHTML(prompt, opts = {}) {
  const esc = opts.esc || defaultEsc;
  const escAttr = opts.escAttr || defaultEscAttr;
  const botId = opts.botId || "";
  const active = Boolean(opts.active);
  const isOwner = Boolean(opts.isOwner);
  const decision = opts.decision || null;
  const draft = opts.draft || {};
  const nowMs = opts.nowMs || Date.now();

  const tool = prompt.tool || "bash";
  const isFile = isFilePrompt(prompt);
  const wakeLabel = formatWakeSourceBadge(prompt.wake_source);
  const expiryText = formatApprovalExpiry(prompt.expires_at, nowMs);
  const statusPill = active
    ? `<span class="pill warn">Awaiting approval</span>`
    : decision
      ? `<span class="pill ${escAttr(formatDecisionBadge(decision).cls)}">${esc(formatDecisionBadge(decision).label)}</span>`
      : `<span class="pill muted">Closed</span>`;

  const bgBadge = prompt.background ? `<span class="pill info">background</span>` : "";
  const toolBadge = `<span class="pill muted">${esc(tool)}</span>`;
  const wakeClass = prompt.wake_source && prompt.wake_source.human_started ? "muted" : "warn";
  const wakeBadge = `<span class="pill ${wakeClass}" title="Turn wake source">${visibleHTML(wakeLabel, esc)}</span>`;
  const expBadge = active && expiryText ? `<span class="bash-approval-expiry muted small">${esc(expiryText)}</span>` : "";

  const reasonText = prompt.reason || (prompt.opaque ? prompt.opaque_reason : "") || "";
  const reason = prompt.reason
    ? reasonHTML(prompt.reason_parts, prompt.reason, esc)
    : prompt.opaque
      ? `Cannot be checked statically: ${reasonHTML(null, prompt.opaque_reason, esc) || "unreadable shell construct"}`
      : "";

  let actionsHTML = "";
  if (active) {
    if (!isOwner) {
      actionsHTML = `<div class="bash-approval-readonly muted small">Only the Pod owner can approve or deny ${isFile ? "file writes" : "commands"}.</div>`;
    } else {
      const busy = Boolean(draft.submitting);
      const denyReason = draft.denyReason || "";
      const exactOnly = Boolean(prompt.allow_pattern_exact_only);
      const allowPattern = exactOnly
        ? (prompt.suggested_allow_pattern || "")
        : (draft.allowPattern !== undefined ? draft.allowPattern : (prompt.suggested_allow_pattern || ""));
      const showAlwaysAllow = Boolean(prompt.can_always_allow && !prompt.opaque && prompt.mode === "rules");
      const alwaysAllowDisabledNote = showAlwaysAllow ? "" : `<div class="bash-approval-hint muted small">${esc(alwaysAllowUnavailableNote(prompt))}</div>`;

      actionsHTML = `
        <div class="bash-approval-actions" data-approval-id="${escAttr(prompt.id)}" data-bot-id="${escAttr(botId)}" data-cmd-hash="${escAttr(prompt.command_sha256 || "")}" data-matched-rule-pattern="${escAttr(prompt.matched_rule_pattern || "")}">
          <div class="bash-approval-primary-row">
            <button type="button" class="btn primary small" data-action="bash-approval-approve" data-approval-id="${escAttr(prompt.id)}" data-bot-id="${escAttr(botId)}" data-cmd-hash="${escAttr(prompt.command_sha256 || "")}" ${busy ? "disabled" : ""}>${busy ? "Working…" : "Approve"}</button>
            <input type="text" class="bash-approval-deny-input" data-approval-deny-input="${escAttr(prompt.id)}" value="${escAttr(denyReason)}" placeholder="Optional deny reason…" maxlength="500" ${busy ? "disabled" : ""}>
            <button type="button" class="btn danger small" data-action="bash-approval-deny" data-approval-id="${escAttr(prompt.id)}" data-bot-id="${escAttr(botId)}" ${busy ? "disabled" : ""}>Deny</button>
          </div>
          ${
            showAlwaysAllow
              ? `<div class="bash-approval-always-row">
                  <label class="small muted" for="ba-pat-${escAttr(prompt.id)}">${exactOnly ? "Exact allow pattern:" : "Allow pattern:"}</label>
                  <input type="text" id="ba-pat-${escAttr(prompt.id)}" class="bash-approval-pattern-input mono" dir="ltr" data-approval-pattern-input="${escAttr(prompt.id)}" value="${escAttr(allowPattern)}" maxlength="512" ${exactOnly ? "readonly" : ""} ${busy ? "disabled" : ""}>
                  <button type="button" class="btn ${draft.subsumeWarning ? "danger" : "ghost"} small" data-action="bash-approval-always-allow" data-approval-id="${escAttr(prompt.id)}" data-bot-id="${escAttr(botId)}" data-cmd-hash="${escAttr(prompt.command_sha256 || "")}" ${busy ? "disabled" : ""}>${draft.subsumeWarning ? "Confirm &amp; always allow" : "Approve &amp; always allow"}</button>
                </div>
                <div class="bash-approval-hint muted small">${isFile ? `The rule lets ${esc(tool)} write this file from now on, whatever it writes.` : `${exactOnly ? "The rule covers exactly this command and cannot be made broader" : "The rule covers this command"}, in any folder, not the rest of a longer script.`}</div>
                <div class="bash-approval-pattern-hidden small" data-approval-pattern-hidden ${hasHiddenChars(allowPattern) ? "" : "hidden"}>${hiddenPatternNoteHTML(allowPattern, esc)}</div>
                ${draft.subsumeWarning ? `<div class="bash-approval-subsume-warn small">${esc(draft.subsumeWarning)}</div>` : ""}`
              : alwaysAllowDisabledNote
          }
          ${draft.error ? `<div class="bash-approval-error small">${esc(draft.error)}</div>` : ""}
        </div>`;
    }
  } else if (decision) {
    const info = formatDecisionBadge(decision);
    actionsHTML = info.detail ? `<div class="bash-approval-outcome small muted">${visibleHTML(info.detail, esc)}</div>` : "";
  }

  const command = String(prompt.command || "");
  const lines = command.split("\n").length;
  const fileTexts = isFile && Array.isArray(prompt.file_texts) ? prompt.file_texts.map((t) => t.text) : [];
  const cardHides = [command, prompt.description, reasonText, ...fileTexts].some(hasHiddenChars) || [prompt.cwd, prompt.file_path].some(hidesInLine);
  const bodyHTML = isFile
    ? fileChangeHTML(prompt, esc)
    : `${commandBlockHTML(command, esc)}
    ${lines > 10 || command.length > 700 ? `<div class="bash-approval-length small muted">The whole command is in the box: ${lines === 1 ? "1 line" : `${lines} lines`}, ${command.length} characters. Scroll to read all of it.</div>` : ""}`;

  return `<div class="msg bash-approval-card ${active ? "active" : "resolved"}" data-approval-card="${escAttr(prompt.id)}" data-approval-tool="${escAttr(tool)}">
    <div class="bash-approval-head">
      <div class="bash-approval-title">
        <span class="bash-approval-icon" aria-hidden="true">🛡</span>
        <strong>${isFile ? "File Write Approval" : "Command Approval"}</strong>
        ${toolBadge}${bgBadge}${wakeBadge}
      </div>
      <div class="bash-approval-head-right">${expBadge}${statusPill}</div>
    </div>
    <div class="bash-approval-meta small muted">
      <span>${isFile ? "file" : "cwd"}: <code class="mono approval-text" dir="ltr">${oneLineHTML(isFile ? prompt.file_path || "" : prompt.cwd || "/workspace", esc)}</code></span>
      ${prompt.description ? `<span>description: <bdi>${visibleHTML(prompt.description, esc)}</bdi></span>` : ""}
    </div>
    ${cardHides ? `<div class="bash-approval-hidden-warn small" role="note">${esc(HIDDEN_CHARS_WARNING)}</div>` : ""}
    ${isFile && reason ? `<div class="bash-approval-reason small muted">${reason}</div>` : ""}
    ${bodyHTML}
    ${!isFile && reason ? `<div class="bash-approval-reason small muted">${reason}</div>` : ""}
    ${actionsHTML}
  </div>`;
}

export function renderBashApprovalDecisionRowHTML(decision, opts = {}) {
  const esc = opts.esc || defaultEsc;
  const escAttr = opts.escAttr || defaultEscAttr;
  const info = formatDecisionBadge(decision);
  const when = decision.when ? new Date(decision.when).toLocaleString() : "";
  const command = String(decision.command || "");
  const chars = [...command.trim().replace(/[ \t]*\n[ \t]*/g, " ⏎ ")];
  const code = (text) => `<code class="mono approval-text" dir="ltr">${visibleHTML(text, esc)}</code>`;
  const cmdHTML =
    chars.length > 100
      ? `<details class="bash-approval-audit-cmd"><summary>${code(chars.slice(0, 100).join(""))}… <span class="muted">(${chars.length - 100} more characters)</span></summary>${commandBlockHTML(command, esc)}</details>`
      : `<span class="bash-approval-audit-cmd">${code(chars.join(""))}</span>`;
  const hides = hasHiddenChars(command) || hasHiddenChars(info.detail);
  return `<div class="msg bash-approval-audit small muted" data-approval-decision="${escAttr(decision.approval_id || "")}">
    <span class="pill ${escAttr(info.cls)}">${esc(info.label)}</span>
    ${cmdHTML}
    ${info.detail ? `<span class="bash-approval-audit-detail approval-text" dir="ltr">${visibleHTML(info.detail, esc)}</span>` : ""}
    ${hides ? `<span class="bash-approval-hidden-warn">${esc(HIDDEN_CHARS_WARNING)}</span>` : ""}
    ${when ? `<span class="bash-approval-audit-when">${esc(when)}</span>` : ""}
  </div>`;
}

// hiddenPatternNoteHTML shows a pattern whose input field hides something.
export function hiddenPatternNoteHTML(pattern, esc = defaultEsc) {
  if (!hasHiddenChars(pattern)) return "";
  return `${esc(HIDDEN_CHARS_WARNING)} <code class="mono approval-text" dir="ltr">${visibleHTML(pattern, esc)}</code>`;
}

// renderBashApprovalRuleNoteHTML is the line below a rule that needs attention.
export function renderBashApprovalRuleNoteHTML(rule, opts = {}) {
  const esc = opts.esc || defaultEsc;
  const parts = [];
  const text = `${(rule && rule.pattern) || ""} ${(rule && rule.comment) || ""}`;
  if (hasHiddenChars(text)) parts.push(`<div class="bash-approval-hidden-warn">${hiddenPatternNoteHTML(text, esc)}</div>`);
  const old = retiredRuleInfo(rule);
  if (old) {
    const label = old.replacement.length ? "Replace with the new rules" : "Remove this rule";
    parts.push(`<div class="pod-ba-retired"><span>${esc(old.note)}</span> <button type="button" class="btn small ghost" data-action="pod-ba-retire-rule">${label}</button></div>`);
  }
  const noEffect = noEffectRuleNote(rule);
  if (noEffect) parts.push(`<div class="pod-ba-writer-rule">${esc(noEffect)}</div>`);
  const file = fileRuleNote(rule);
  if (file) parts.push(`<div class="pod-ba-writer-rule">${esc(file)}</div>`);
  const writer = writerRuleNote(rule);
  if (writer) parts.push(`<div class="pod-ba-writer-rule">${esc(writer)}</div>`);
  return parts.join("");
}

// The note has no role="status": with it, Firefox gives the pattern field no description.
export function renderBashApprovalRuleRowHTML(rule, idx, total, opts = {}) {
  const esc = opts.esc || defaultEsc;
  const escAttr = opts.escAttr || defaultEscAttr;
  const r = rule || { action: "ask", pattern: "", comment: "" };
  const action = String(r.action || "ask").toLowerCase() === "allow" ? "allow" : "ask";
  const note = renderBashApprovalRuleNoteHTML(r, { esc });
  const noteId = escAttr(`pod-ba-rule-note-${opts.noteId ?? idx}`); // unique in the page, wherever the row is moved to
  return `<div class="pod-ba-rule-row" data-ba-rule-row="${idx}">
    <select class="pod-ba-action" aria-label="Rule action">
      <option value="ask" ${action === "ask" ? "selected" : ""}>Ask</option>
      <option value="allow" ${action === "allow" ? "selected" : ""}>Allow</option>
    </select>
    <input type="text" class="pod-ba-pattern mono" aria-describedby="${noteId}" dir="ltr" value="${escAttr(r.pattern || "")}" placeholder="e.g. rm -rf * or git push *--force*" maxlength="512" aria-label="Command glob pattern">
    <input type="text" class="pod-ba-comment" value="${escAttr(r.comment || "")}" placeholder="Optional note" maxlength="160" aria-label="Rule note">
    <button type="button" class="icon-btn pod-ba-move-up" data-action="pod-ba-move-up" title="Move rule up" aria-label="Move rule up" ${idx === 0 ? "disabled" : ""}>↑</button>
    <button type="button" class="icon-btn pod-ba-move-down" data-action="pod-ba-move-down" title="Move rule down" aria-label="Move rule down" ${idx >= total - 1 ? "disabled" : ""}>↓</button>
    <button type="button" class="icon-btn danger pod-ba-remove" data-action="pod-ba-remove-rule" title="Remove rule" aria-label="Remove rule">×</button>
    <div class="pod-ba-rule-note small" id="${noteId}" aria-live="polite" aria-atomic="true">${note}</div>
  </div>`;
}

// bashWritesNoteHTML says below the Env of a Pod or a bot why every write of a file asks.
// The server finds that out and writes the text (bash_writes_note), as the gate does.
// It can hold a long name without a space, which may break anywhere on a narrow screen.
export function bashWritesNoteHTML(record, esc = defaultEsc, id = "") {
  const note = String((record && record.bash_writes_note) || "");
  return note ? `<div class="vault-warn-inline" data-bash-writes-note="1"${id ? ` id="${id}"` : ""} style="margin-top:6px"><span style="min-width:0;overflow-wrap:anywhere">⚠ ${esc(note)}</span></div>` : "";
}

// envTextareaHTML is the Env of a Pod or a bot with that note, which describes it to a
// screen reader. text is the Env as KEY=VALUE lines.
export function envTextareaHTML(record, { id, rows, text }, esc = defaultEsc) {
  const note = bashWritesNoteHTML(record, esc, `${id}-note`);
  return `<textarea name="env" id="${id}"${note ? ` aria-describedby="${id}-note"` : ""} rows="${rows}" placeholder="KEY=VALUE">${esc(text)}</textarea>${note}`;
}

// syncBashWritesNote redraws the note of that textarea for a record that the server just sent.
export function syncBashWritesNote(textarea, record, esc = defaultEsc) {
  if (!textarea) return;
  const id = `${textarea.id}-note`;
  const shown = textarea.nextElementSibling;
  if (shown && shown.id === id) shown.remove();
  const html = bashWritesNoteHTML(record, esc, id);
  if (html) {
    textarea.insertAdjacentHTML("afterend", html);
    textarea.setAttribute("aria-describedby", id);
  } else {
    textarea.removeAttribute("aria-describedby");
  }
}

export function renderPodBashApprovalSectionHTML(pod, opts = {}) {
  const esc = opts.esc || defaultEsc;
  const escAttr = opts.escAttr || defaultEscAttr;
  const isNew = Boolean(opts.isNew);
  const locked = Boolean(opts.locked);
  const isOwner = Boolean(opts.isOwner);
  const lockEmoji = opts.lockEmoji || "🔒";

  if (isNew) {
    return `<div class="field pod-ba-field">
      <label>Bash Command Approvals</label>
      <div class="vault-pod-box small muted">New Pods start with command approvals <b>Off</b>. Configure Rules or All-commands mode in <b>Pod Settings → Runtime</b> after creating the Pod.</div>
    </div>`;
  }

  const norm = normalizeBashApprovalPolicy(pod && pod.bash_approval_policy);
  const meta = bashApprovalModeMeta(norm.mode);

  if (!isOwner) {
    const modeNote = !locked ? ` Active mode: <b>${esc(meta.status)}</b>.` : "";
    return `<div class="field pod-ba-field">
      <label>Bash Command Approvals</label>
      <div class="vault-pod-box small muted">Only the Pod owner can configure bash approval gates.${modeNote}</div>
    </div>`;
  }

  if (locked) {
    return `<div class="field pod-ba-field">
      <label>Bash Command Approvals</label>
      <div class="vault-pod-box small muted">${lockEmoji} Encrypted Pod is locked — unlock this Pod to view or modify bash command approval rules.</div>
    </div>`;
  }

  const rowsHTML = norm.rules
    .map((r, i) => renderBashApprovalRuleRowHTML(r, i, norm.rules.length, { esc, escAttr }))
    .join("");

  return `<div class="field pod-ba-field" data-pod-ba-card="${escAttr(pod.id)}">
    <div class="pod-firewall-head">
      <label for="pod-ba-mode-select">Bash Command Approvals</label>
      <span class="${meta.pillClass}" id="pod-ba-status">${esc(meta.status)}</span>
    </div>
    <div class="pod-firewall-box">
      <div class="pod-ba-top-row">
        <select id="pod-ba-mode-select">
          <option value="off" ${norm.mode === "off" ? "selected" : ""}>Off (default)</option>
          <option value="rules" ${norm.mode === "rules" ? "selected" : ""}>Rules (ordered globs)</option>
          <option value="all" ${norm.mode === "all" ? "selected" : ""}>All commands</option>
        </select>
        <label class="pod-ba-timeout-wrap" for="pod-ba-timeout-hours">
          <span class="small muted">Expire (hours, 0 = never):</span>
          <input type="number" id="pod-ba-timeout-hours" min="0" max="${MAX_BASH_APPROVAL_TIMEOUT_HOURS}" step="1" value="${escAttr(String(norm.timeout_hours))}">
        </label>
      </div>
      <div class="hint pod-ba-mode-note" id="pod-ba-mode-note">${esc(meta.note)}</div>
      <div class="hint small muted"><code>Rules</code> mode reads the command line as written as a guardrail against mistakes and known shapes, not a security boundary against a bot determined to evade it: it does not know what an arbitrary program does with its own options or files (such as <code>make</code>, <code>pip</code>, or a script on disk), so those run on human-started turns unless a rule names them; for checked programs (<code>git</code>, <code>tar</code>, <code>rsync</code>, <code>ssh</code>, <code>scp</code>, <code>sftp</code>, <code>curl</code>, <code>wget</code>, <code>sed</code>, <code>find</code>, <code>kubectl</code>, <code>terraform</code>, <code>doctl</code>) it reads options against positive allow-lists and asks on any it does not know. <code>npm</code>, <code>pnpm</code> and <code>yarn</code> run with the usual subcommands and options, ask for any option behind <code>--</code>, and always ask for the rest. Programs that run the command behind them (<code>npx</code>, <code>uv run</code>, <code>env</code>, <code>xargs</code>, <code>sh -c</code>) always ask, and no rule can allow them. Other forms that start a program or change the system ask too, such as <code>fd -x</code>, <code>rg --pre</code>, <code>docker run</code> and <code>ip link set</code>; so does a variable outside of double quotes in such a program (<code>rg $PATTERN</code>; <code>rg -e "$PATTERN"</code> runs). Programs that can write files (<code>cp</code>, <code>mv</code>, <code>tar</code>, <code>wget</code>, <code>git clone</code>, <code>ffmpeg</code> and others) always ask, whatever their arguments are, and some others do in the form that writes (<code>apt install</code>, <code>tree -o</code>, <code>openssl … -out</code>). So do commands that change the settings of later ones (<code>mise trust</code>, <code>pip config set</code>). <code>curl</code>, <code>sort</code>, <code>uniq</code>, <code>shuf</code> and <code>iconv</code> ask when they write a file, or when a variable or wildcard could make them do so; for <code>curl</code>, double quotes behind a fixed start help, as in <code>"https://host/$NAME"</code>, and so does <code>--</code> in front of the address. For all of these only an <code>allow</code> rule for exactly that command, without wildcards, lets one run, and only when nothing else is in the call. The tools <code>write_file</code> and <code>edit_file</code> ask for the same files as a redirection (<code>&gt;</code>) to them would: ssh, git and package manager settings, git hooks, startup files and the like. Only an <code>allow</code> rule such as <code>write_file /workspace/app/package.json</code> lets one through. In <code>All commands</code> mode they ask for these files too, whatever the rules are. Tools that save an image under a given name refuse such a name in both modes. Rules with wildcards that match such commands are marked below, and so are <code>allow</code> rules that have no effect because their commands always ask (except for <code>sed</code>, <code>find</code> and <code>test</code>). Note: <code>*</code> matches across <code>/</code> and spaces, so keep <code>ask</code> rules for nested/trailing slashes above any temp-dir <code>allow</code> rules (the starter preset guards <code>/tmp/*/*</code> and <code>/tmp/*/</code> before allowing single-segment <code>/tmp/?*</code>). <code>All commands</code> gates every <code>bash</code>, <code>monitor</code>, <code>pod_services</code> (start/reload/restart), and <code>shader_view</code> service launch. It also holds the Pod's startup files: <code>/workspace/etc/bootstrap.sh</code> and the autostart services of <code>/workspace/etc/services.toml</code> run at Pod start only with the content the owner approved. A changed file is not run and waits for approval (<b>Startup files</b> in the Container tab). What those files call or load is not checked. Container isolation and the egress firewall above remain the real sandbox.</div>

      <div class="pod-ba-rules-wrap" id="pod-ba-rules-wrap" ${norm.mode === "rules" ? "" : "hidden"}>
        <div class="pod-firewall-group-head">
          <span class="pod-firewall-group-title">Ordered Rules <span class="muted small">(first match wins; evaluated per simple command)</span></span>
          <div class="pod-ba-rule-btns">
            <button type="button" class="btn small ghost" data-action="pod-ba-load-preset" data-pod-id="${escAttr(pod.id)}" title="Load short starter examples (not a security boundary)">Load Starter Preset</button>
            <button type="button" class="btn small ghost" data-action="pod-ba-add-rule" data-pod-id="${escAttr(pod.id)}">+ Add Rule</button>
          </div>
        </div>
        <div id="pod-ba-preset-confirm" hidden></div>
        <div class="pod-ba-rules-list" id="pod-ba-rules-list">${rowsHTML}</div>
        <div class="small muted pod-fw-empty" id="pod-ba-rules-empty" ${norm.rules.length > 0 ? "hidden" : ""}>No rules configured. Human-started turns allow unmatched commands, except programs that can write files; non-human wakes ask on unmatched commands.</div>

        <div class="pod-ba-tester" id="pod-ba-tester">
          <div class="pod-firewall-group-title">Test a Command or a File Write</div>
          <div class="pod-ba-test-row">
            <select id="pod-ba-test-tool" aria-label="What to test">
              <option value="bash">Command</option>
              <option value="write_file">write_file: path</option>
              <option value="edit_file">edit_file: path</option>
            </select>
            <textarea id="pod-ba-test-cmd" class="mono" rows="2" dir="ltr" spellcheck="false" autocapitalize="off" placeholder="e.g. echo ok && rm -rf /workspace/build, or a path for a file tool" aria-label="Command or path to test against rules"></textarea>
            <select id="pod-ba-test-wake" aria-label="Simulated wake source">
              <option value="human">Human turn</option>
              <option value="nonhuman">Non-human wake (timer/webhook/bot)</option>
            </select>
            <button type="button" class="btn small ghost" data-action="pod-ba-test" data-pod-id="${escAttr(pod.id)}">Test</button>
          </div>
          <div class="small muted">Uses this Pod's own PATH and HOME. A bot that sets its own is judged with those, so it can be asked where this test says a command runs.</div>
          <div class="small" id="pod-ba-test-result" role="status"></div>
        </div>
      </div>

      <div class="pod-firewall-error" id="pod-ba-error" hidden></div>
    </div>
  </div>`;
}

package bashgate

import (
	"path"
	"regexp"
	"strings"
)

// procFolder is a link of the kernel to the folder, or to the root, of a process. Which
// process that is cannot be told, so every one counts as a program of the same script.
var procFolder = regexp.MustCompile(`^proc/(?:self|thread-self|[0-9]+)(?:/task/[0-9]+)?/(cwd|root)$`)

// throughProc reads an absolute path that goes through such a link, /proc/self/cwd/a or
// /dev/../proc/self/root/b, and returns where it leads: a, which counts from the folder of
// the script and is relative, or /b. A .. behind the link leaves its target, as in the
// kernel, and not the link.
func throughProc(p string) (to string, relative, ok bool) {
	if !strings.HasPrefix(p, "/") {
		return "", false, false
	}
	var at []string
	for _, c := range strings.Split(p, "/") {
		switch {
		case c == "" || c == ".":
		case c == ".." && len(at) > 0 && at[len(at)-1] != "..":
			at = at[:len(at)-1]
		case c == ".." && !relative:
		default:
			at = append(at, c)
			if relative || c != "cwd" && c != "root" {
				continue
			}
			if m := procFolder.FindStringSubmatch(strings.Join(at, "/")); m != nil {
				at, relative, ok = nil, m[1] == "cwd", true
			}
		}
	}
	if relative {
		return path.Join(append([]string{"."}, at...)...), true, true
	}
	return "/" + strings.Join(at, "/"), false, ok
}

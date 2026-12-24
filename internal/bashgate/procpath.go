package bashgate

import (
	"path"
	"regexp"
	"slices"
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

// leavesLink reports whether an absolute path is below /proc or /dev at any point and has
// a .. in it. Many names there are links to folders (/dev/fd, /proc/thread-self, /proc/net),
// and a .. behind one leaves its target, so such a path can lead anywhere. Which names are
// links is not looked at: nobody needs a .. there.
func leavesLink(p string) bool {
	any, _ := upInKernelFolder(p)
	return any
}

// leavesLinkFrom is for a relative path in a folder. Only a .. behind the name in /proc or
// /dev counts, because the folder is often a guess: ../dev/a is no device in a project.
func leavesLinkFrom(dir, p string) bool {
	_, behind := upInKernelFolder(dir + "/" + p)
	return behind
}

func upInKernelFolder(p string) (any, behind bool) {
	if !strings.HasPrefix(p, "/") {
		return false, false
	}
	var at []string
	up, inside := false, false
	for _, c := range strings.Split(p, "/") {
		switch c {
		case "", ".":
		case "..":
			up, behind = true, behind || inside
			at = at[:max(0, len(at)-1)]
		default:
			at = append(at, c)
			inside = inside || at[0] == "proc" || at[0] == "dev"
		}
	}
	return up && inside, behind
}

// nameLeavesLink is the same for a word of an owner's command, from any folder: a name that
// starts with a .. can begin at the root.
func nameLeavesLink(word string) bool {
	return slices.ContainsFunc(append(pathsInCommand(word), word), func(p string) bool {
		p = knownStart.ReplaceAllString(p, "./")
		return leavesLink(p) || !strings.HasPrefix(p, "/") && strings.HasPrefix(path.Clean(p), "../") && leavesLinkFrom("", p)
	})
}

var knownStart = regexp.MustCompile(`^(?:~|\$(?:HOME|PWD|\{HOME\}|\{PWD\}))/`)

var descriptorFolder = regexp.MustCompile(`^/(?:proc/[^/]+(?:/task/[^/]+)?/fd/[0-9]+|dev/(?:fd/[0-9]+|stdin|stdout|stderr))/.`)

// belowDescriptor reports whether a clean path goes on behind an open file, /dev/fd/3/a,
// which is a folder then: exec 3< /usr/local/bin.
func belowDescriptor(p string) bool {
	to, _, _ := throughProc(p)
	return descriptorFolder.MatchString(p) || descriptorFolder.MatchString(to)
}

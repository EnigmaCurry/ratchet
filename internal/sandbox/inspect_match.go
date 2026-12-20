package sandbox

import "strings"

// sameImageRef reports whether got, the Config.Image a runtime reports for a
// container, names want, the image reference ratchet created it from. Docker
// keeps Config.Image exactly as the create request gave it, but Podman's
// compatible API reports the reference it resolved: a short name such as
// "ratchet-sandbox:latest" comes back as "localhost/ratchet-sandbox:latest" (a
// local build) or "docker.io/library/debian:trixie" (a pull). Comparing the
// strings as given made every ensure on Podman treat a healthy running Pod as
// built from another image, and remove and recreate its containers.
//
// The match is one-sided: the references must be equal (with the implied
// ":latest"), except that a wanted short name with no registry part also
// matches the forms a runtime resolves it to. A wanted reference that names a
// registry is never loosened, so two different images never compare equal.
func sameImageRef(got, want string) bool {
	g, w := withDefaultTag(got), withDefaultTag(want)
	if w == "" {
		return false
	}
	if g == w {
		return true
	}
	if hasImageRegistry(w) {
		return false
	}
	if g == "localhost/"+w {
		return true
	}
	if strings.Contains(w, "/") {
		return g == "docker.io/"+w
	}
	return g == "docker.io/library/"+w
}

// withDefaultTag trims ref and appends the implied ":latest" when it has
// neither a tag nor a digest.
func withDefaultTag(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.Contains(ref, "@") {
		return ref
	}
	if !strings.Contains(ref[strings.LastIndex(ref, "/")+1:], ":") {
		ref += ":latest"
	}
	return ref
}

// hasImageRegistry reports whether ref's first path component is a registry
// host (contains "." or ":", or is "localhost"), as the Docker reference
// grammar decides it.
func hasImageRegistry(ref string) bool {
	i := strings.Index(ref, "/")
	if i < 0 {
		return false
	}
	first := ref[:i]
	return first == "localhost" || strings.ContainsAny(first, ".:")
}

// onNetwork reports whether a container inspected as insp was created on the
// user-defined network netName. Docker reports such a container's
// HostConfig.NetworkMode as the network's name; Podman's compatible API
// reports "bridge" and names the network only under NetworkSettings.Networks.
func onNetwork(insp *ContainerInspect, netName string) bool {
	if insp == nil {
		return false
	}
	if insp.HostConfig.NetworkMode == netName {
		return true
	}
	switch insp.HostConfig.NetworkMode {
	case "bridge", "default", "":
		_, ok := insp.NetworkSettings.Networks[netName]
		return ok
	}
	return false
}

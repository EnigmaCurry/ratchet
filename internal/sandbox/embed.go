package sandbox

import _ "embed"

// EmbeddedSandboxDockerfile is the canonical ratchet-sandbox Dockerfile
// embedded directly into the Ratchet binary so single-binary users can run
// `ratchet sandbox build` without cloning the repository.
//
//go:embed sandbox.Dockerfile
var EmbeddedSandboxDockerfile string

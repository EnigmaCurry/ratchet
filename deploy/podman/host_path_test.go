package podman_test

import "os"

// The tests run scripts with the host's own tools, which they look up on PATH and link into a
// directory of their own. The system's come first, whatever the shell put before them: an
// agent's shell can have a stand-in for rm there that does not work outside of it (backlog
// #282). A tool that is in neither directory is found on PATH as before.
func init() { os.Setenv("PATH", "/usr/bin:/bin:"+os.Getenv("PATH")) }

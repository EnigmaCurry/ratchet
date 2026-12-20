package sandbox

// cryptmountPath is where the operator sandbox image carries the cryptmount
// helper binary (internal/sandbox/cryptmount), which mounts an encrypted
// Pod's gocryptfs workspace from its helper container (backlog #103).
const cryptmountPath = "/usr/local/libexec/ratchet/cryptmount"

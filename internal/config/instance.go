package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// InstanceIDFile is the file under the data directory that keeps a generated
// instance id.
const InstanceIDFile = "instance-id"

// instanceIDRe keeps an instance id safe as a container label value and
// unquoted in a shell word (clean.sh's --filter label=ratchet.instance=$ID).
var instanceIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidInstanceID reports whether id is a well-formed instance id.
func ValidInstanceID(id string) bool { return instanceIDRe.MatchString(id) }

// EnsureInstanceID returns the instance id: explicit (RATCHET_INSTANCE_ID)
// when set, else the one kept in dataDir/instance-id, generating that file
// once (32 hex characters, mode 0600). The file is created atomically: the id
// is written to a private temporary file that is then hard-linked into
// place, so two processes starting at once agree on one id and nobody ever
// reads a half-written file. A file holding a malformed id is an error, never
// overwritten; an empty one (left by a crash in the exclusive-create fallback
// for filesystems without hard links) is treated as absent and replaced.
func EnsureInstanceID(dataDir, explicit string) (string, error) {
	if explicit = strings.TrimSpace(explicit); explicit != "" {
		if !ValidInstanceID(explicit) {
			return "", fmt.Errorf("config: invalid RATCHET_INSTANCE_ID %q", explicit)
		}
		return explicit, nil
	}
	if strings.TrimSpace(dataDir) == "" {
		return "", errors.New("config: no data directory for the instance id")
	}
	path := filepath.Join(dataDir, InstanceIDFile)
	id, err := readInstanceID(path)
	empty := errors.Is(err, errEmptyInstanceID)
	if err == nil || (!empty && !errors.Is(err, os.ErrNotExist)) {
		return id, err
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("config: generate instance id: %w", err)
	}
	id = hex.EncodeToString(b[:])
	tmp, err := os.CreateTemp(dataDir, ".instance-id-*")
	if err != nil {
		return "", fmt.Errorf("config: write instance id: %w", err)
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err == nil {
		_, err = tmp.WriteString(id + "\n")
		if err == nil {
			err = tmp.Sync()
		}
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return "", fmt.Errorf("config: write instance id: %w", err)
		}
	} else {
		tmp.Close()
		return "", fmt.Errorf("config: write instance id: %w", err)
	}
	if empty {
		// An empty file is what a crash inside createInstanceIDExclusive
		// leaves (created, not yet written): replace it with the complete
		// temporary file and keep whatever the file then holds.
		if err := os.Rename(tmp.Name(), path); err != nil {
			return "", fmt.Errorf("config: write instance id: %w", err)
		}
		return readInstanceID(path)
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return readInstanceID(path) // another process won the race
		}
		// A filesystem without hard links: an exclusive create still lets
		// only one process write the file.
		return createInstanceIDExclusive(path, id)
	}
	return id, nil
}

func createInstanceIDExclusive(path, id string) (string, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return readInstanceID(path)
		}
		return "", fmt.Errorf("config: write instance id: %w", err)
	}
	_, err = f.WriteString(id + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("config: write instance id: %w", err)
	}
	return id, nil
}

// errEmptyInstanceID is an instance-id file with nothing in it, which
// EnsureInstanceID treats as absent.
var errEmptyInstanceID = errors.New("config: empty instance id file")

func readInstanceID(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return "", errEmptyInstanceID
	}
	if !ValidInstanceID(id) {
		return "", fmt.Errorf("config: %s holds a malformed instance id; fix or remove it", path)
	}
	return id, nil
}

// WithInstanceID returns c with the instance id that EnsureInstanceID gives for it. It is for
// the server; other commands use WithExistingInstanceID.
func (c Config) WithInstanceID() (Config, error) {
	id, err := EnsureInstanceID(c.DataDir, c.InstanceID)
	if err != nil {
		return c, err
	}
	c.InstanceID = id
	return c, nil
}

// ErrNoInstanceID is a data directory without an instance id, and none configured: no server
// has run with it.
var ErrNoInstanceID = errors.New("config: no instance id")

// WithExistingInstanceID returns c with the instance id that WithInstanceID gives the server,
// but makes none: it fails with ErrNoInstanceID if there is none yet. Every command that
// changes or removes something of the Pods on the container engine takes its configuration
// from here, and stops on an error: without the id nothing tells another instance's
// containers and volumes from its own, and with a new one its own would be another's.
func (c Config) WithExistingInstanceID() (Config, error) {
	id, err := ReadInstanceID(c.DataDir, c.InstanceID)
	if err == nil && id == "" {
		err = fmt.Errorf("%w in %q", ErrNoInstanceID, c.DataDir)
	}
	if err != nil {
		return c, err
	}
	c.InstanceID = id
	return c, nil
}

// ReadInstanceID is EnsureInstanceID for one that only looks: it makes no file, and
// returns "" when the instance has no id yet.
func ReadInstanceID(dataDir, explicit string) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		return EnsureInstanceID(dataDir, explicit)
	}
	id, err := readInstanceID(filepath.Join(dataDir, InstanceIDFile))
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errEmptyInstanceID) {
		return "", nil
	}
	return id, err
}

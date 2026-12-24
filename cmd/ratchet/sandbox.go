package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// newSandbox returns the server's sandbox manager, which knows the keys of the encrypted
// Pods from vt, and the Pods, their limits and the users' quotas from st.
func newSandbox(cfg config.Config, st *store.SQLiteStore, vt *vault.Vault) (*sandbox.SandboxManager, error) {
	sb, err := sandbox.NewManager(cfg)
	if err != nil {
		return nil, err
	}
	sb.SetKeyring(vt)
	sb.SetUserQuotaLookup(userQuotaLookup(st.GetUser))
	sb.SetPodLister(st.ListPods)
	sb.SetPodLookup(st.GetPod)
	return sb, nil
}

// runSandbox implements `ratchet sandbox <build|dockerfile>`.
func runSandbox(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: ratchet sandbox <build|dockerfile> [flags]")
		return 2
	}
	switch args[0] {
	case "dockerfile":
		fmt.Print(sandbox.EmbeddedSandboxDockerfile)
		return 0
	case "build":
		return runSandboxBuild(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "ratchet sandbox: unknown subcommand %q\n", args[0])
		return 2
	}
}

func runSandboxBuild(args []string) int {
	cfg := config.FromEnv()
	fs := flag.NewFlagSet("sandbox build", flag.ContinueOnError)
	tag := fs.String("tag", cfg.SandboxImage, "Image tag to build (default RATCHET_SANDBOX_IMAGE or ratchet-sandbox:latest)")
	runtime := fs.String("runtime", cfg.ContainerRuntime, "Container CLI: auto, docker, or podman (experimental)")
	dockerfilePath := fs.String("dockerfile", "", "Optional custom Dockerfile path (default: embedded ratchet-sandbox Dockerfile)")
	noCache := fs.Bool("no-cache", false, "Pass --no-cache to container build")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*tag) == "" {
		*tag = "ratchet-sandbox:latest"
	}

	cliBin, err := resolveContainerCLI(*runtime)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet sandbox build: %v\n", err)
		return 1
	}
	if strings.Contains(strings.ToLower(filepath.Base(cliBin)), "podman") {
		fmt.Fprintln(os.Stderr, "Warning: Podman backend is experimental; Docker is the primary supported backend.")
	}

	buildDir := ""
	df := strings.TrimSpace(*dockerfilePath)
	if df == "" {
		tmp, err := os.MkdirTemp("", "ratchet-sandbox-build-*")
		if err != nil {
			fmt.Fprintf(os.Stderr, "ratchet sandbox build: create temp dir: %v\n", err)
			return 1
		}
		defer os.RemoveAll(tmp)
		df = filepath.Join(tmp, "Dockerfile")
		if err := os.WriteFile(df, []byte(sandbox.EmbeddedSandboxDockerfile), 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "ratchet sandbox build: write embedded Dockerfile: %v\n", err)
			return 1
		}
		buildDir = tmp
	} else {
		buildDir = filepath.Dir(df)
	}

	cmdArgs := []string{"build", "-t", *tag, "-f", df}
	if *noCache {
		cmdArgs = append(cmdArgs, "--no-cache")
	}
	cmdArgs = append(cmdArgs, buildDir)

	fmt.Fprintf(os.Stderr, "Building %s using %s...\n", *tag, cliBin)
	cmd := exec.Command(cliBin, cmdArgs...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "ratchet sandbox build: %v\n", err)
		return 1
	}
	fmt.Printf("Built %s cleanly with %s.\n", *tag, cliBin)
	return 0
}

func resolveContainerCLI(runtime string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(runtime)) {
	case "podman":
		return exec.LookPath("podman")
	case "docker":
		return exec.LookPath("docker")
	default:
		if p, err := exec.LookPath("docker"); err == nil {
			return p, nil
		}
		if p, err := exec.LookPath("podman"); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("neither `docker` nor `podman` found in PATH")
	}
}

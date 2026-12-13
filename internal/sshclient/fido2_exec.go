package sshclient

// `fido2-assert` CLI fallback for platforms without native /dev/hidraw* access.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// fido2AssertAvailable reports whether `fido2-assert` is on PATH.
func fido2AssertAvailable() bool {
	_, err := exec.LookPath("fido2-assert")
	return err == nil
}

// fido2AssertUnlock issues the assertion via the `fido2-assert` CLI and posts
// the result to unlock/finish.
func (c *Config) fido2AssertUnlock(ctx context.Context, podRef string, stderr io.Writer) error {
	begin, err := c.beginUnlock(ctx, podRef)
	if err != nil {
		return err
	}
	if !fido2AssertAvailable() {
		return errors.New("fido2-assert not found on PATH")
	}

	groups := groupCredentialsBySalt(begin.Credentials)
	var lastErr error
	for _, group := range groups {
		res, err := runFIDO2Assert(ctx, begin, group, stderr)
		if err != nil {
			lastErr = err
			continue
		}
		if err := c.finishUnlock(ctx, podRef, res, begin.ChallengeID); err != nil {
			return err
		}
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("fido2-assert failed for all credentials")
	}
	return lastErr
}

func runFIDO2Assert(ctx context.Context, begin *UnlockBeginResponse, group []UnlockCredential, stderr io.Writer) (*AssertionResult, error) {
	salt1, err := group[0].salt1()
	if err != nil {
		return nil, err
	}

	args := []string{"-G", "-h", "-r", begin.RPID, "-S", hex.EncodeToString(salt1)}
	for _, c := range group {
		args = append(args, "-i", c.CredentialID)
	}

	cmd := exec.CommandContext(ctx, "fido2-assert", args...)
	cmd.Env = append(os.Environ(),
		"FIDO2_CHALLENGE="+begin.Challenge,
		"FIDO2_ORIGIN="+begin.Origin,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("fido2-assert: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return parseFIDO2AssertOutput(out, begin.Challenge, begin.Origin)
}

// parseFIDO2AssertOutput parses the CLI's JSON (base64url fields) into an
// AssertionResult. client_data_json falls back to the locally-built value using
// the challenge/origin when the tool omits it.
func parseFIDO2AssertOutput(out []byte, challenge, origin string) (*AssertionResult, error) {
	var raw struct {
		ID                string `json:"id"`
		RawID             string `json:"raw_id"`
		ClientDataJSON    string `json:"client_data_json"`
		AuthenticatorData string `json:"authenticator_data"`
		Signature         string `json:"signature"`
		PRFOutput         string `json:"prf_output"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("fido2-assert: parse output: %w", err)
	}

	idStr := raw.RawID
	if idStr == "" {
		idStr = raw.ID
	}
	credID, err := b64urlDecodeLoose(idStr)
	if err != nil {
		return nil, fmt.Errorf("fido2-assert: invalid credential id: %w", err)
	}

	var clientDataJSON []byte
	if raw.ClientDataJSON != "" {
		clientDataJSON, err = b64urlDecodeLoose(raw.ClientDataJSON)
		if err != nil {
			return nil, fmt.Errorf("fido2-assert: invalid client_data_json: %w", err)
		}
	} else {
		clientDataJSON = buildClientDataJSON(challenge, origin)
	}

	authData, err := b64urlDecodeLoose(raw.AuthenticatorData)
	if err != nil {
		return nil, fmt.Errorf("fido2-assert: invalid authenticator_data: %w", err)
	}
	sig, err := b64urlDecodeLoose(raw.Signature)
	if err != nil {
		return nil, fmt.Errorf("fido2-assert: invalid signature: %w", err)
	}
	prf, err := b64urlDecodeLoose(raw.PRFOutput)
	if err != nil || len(prf) != 32 {
		return nil, fmt.Errorf("fido2-assert: invalid prf_output (want 32 bytes)")
	}

	return &AssertionResult{
		CredentialID:   credID,
		ClientDataJSON: clientDataJSON,
		AuthData:       authData,
		Signature:      sig,
		PRFOutput:      prf,
	}, nil
}

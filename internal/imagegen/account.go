package imagegen

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/origin"
	"github.com/EnigmaCurry/ratchet/internal/sshconn"
)

// SameServer reports whether two base URLs reach the same image server, so that a key for
// one may be sent to the other: the same scheme, host and port, or for ssh:// the same
// destination and forwarded port. An empty URL is DefaultBaseURL.
func SameServer(a, b string) bool {
	a, b = cmp.Or(strings.TrimSpace(a), DefaultBaseURL), cmp.Or(strings.TrimSpace(b), DefaultBaseURL)
	if strings.HasPrefix(a, "ssh://") || strings.HasPrefix(b, "ssh://") {
		targetA, portA, _, errA := parseSSHURL(a)
		targetB, portB, _, errB := parseSSHURL(b)
		return errA == nil && errB == nil && targetA == targetB && portA == portB
	}
	return origin.Same(a, b)
}

// AdminsOnly says why an ssh:// address is refused, or not used although it is saved.
const AdminsOnly = "only an admin's account may use an ssh:// image address"

// IsSSH reports whether baseURL is reached through an ssh process of this server.
func IsSSH(baseURL string) bool {
	scheme, _, ok := strings.Cut(strings.TrimSpace(baseURL), "://")
	return ok && strings.EqualFold(scheme, "ssh")
}

// CheckURL returns an error if a user must not save baseURL, trimmed, as an image address.
func CheckURL(baseURL string) error {
	if len(baseURL) > sshconn.MaxURL {
		return fmt.Errorf("image_base_url must not be longer than %d bytes", sshconn.MaxURL)
	}
	if strings.HasPrefix(baseURL, "ssh://") {
		_, _, _, err := parseSSHURL(baseURL)
		return err
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" || !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		return errors.New("image_base_url must be empty or an http://, https://, or ssh:// URL")
	}
	return nil
}

// SSHHost returns ssh:// and the host of an ssh:// address, without user, port and path, or
// "" if it has none.
func SSHHost(baseURL string) string {
	target, _, _, err := parseSSHURL(strings.TrimSpace(baseURL))
	if err != nil {
		return ""
	}
	host := target[strings.LastIndex(target, "@")+1:]
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return "ssh://" + host
}

// Account completes the image settings of an account (nil: none) with those of the server.
// An own ssh:// address counts only while the account is an admin's: anyone else has none,
// and neither the key and the model that go with it, unless it is the server's own address.
// The server's key goes only to the server's own URL: an account that has another one and
// no key gets none. enabled is true when there is a key or a URL, but false for an account whose
// own key cannot be read: nothing stands in for that.
func Account(us *model.UserSettings, admin bool, serverURL, serverKey, serverModel string) (baseURL, apiKey, modelName string, enabled bool) {
	switch {
	case us == nil:
	case admin || !IsSSH(us.ImageBaseURL):
		baseURL, apiKey, modelName = us.ImageBaseURL, us.ImageAPIKey, us.ImageModel
	case SameServer(us.ImageBaseURL, serverURL):
		apiKey, modelName = us.ImageAPIKey, us.ImageModel
	}
	baseURL = cmp.Or(baseURL, serverURL)
	if us != nil && us.ImageAPIKeyUnreadable {
		return baseURL, "", cmp.Or(modelName, serverModel), false
	}
	if apiKey == "" && SameServer(baseURL, serverURL) {
		apiKey = serverKey
	}
	return baseURL, apiKey, cmp.Or(modelName, serverModel), apiKey != "" || baseURL != ""
}

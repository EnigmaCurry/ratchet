package imagegen

import (
	"cmp"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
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
	return llm.SameOrigin(a, b)
}

// Account completes the image settings of an account (nil: none) with those of the server.
// The server's key goes only to the server's own URL: an account that has another one and
// no key gets none. enabled is true when there is a key or a URL.
func Account(us *model.UserSettings, serverURL, serverKey, serverModel string) (baseURL, apiKey, modelName string, enabled bool) {
	if us != nil {
		baseURL, apiKey, modelName = us.ImageBaseURL, us.ImageAPIKey, us.ImageModel
	}
	baseURL = cmp.Or(baseURL, serverURL)
	if apiKey == "" && SameServer(baseURL, serverURL) {
		apiKey = serverKey
	}
	return baseURL, apiKey, cmp.Or(modelName, serverModel), apiKey != "" || baseURL != ""
}

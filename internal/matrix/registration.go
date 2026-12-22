package matrix

import (
	"regexp"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"gopkg.in/yaml.v3"
)

// idPattern matches a bot or Pod ID (a lowercase UUID). Its fixed format keeps
// one instance's namespace from matching another's bridge bot or ghosts.
const idPattern = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`

type registration struct {
	ID              string     `yaml:"id"`
	URL             string     `yaml:"url"`
	ASToken         string     `yaml:"as_token"`
	HSToken         string     `yaml:"hs_token"`
	SenderLocalpart string     `yaml:"sender_localpart"`
	RateLimited     bool       `yaml:"rate_limited"`
	Namespaces      namespaces `yaml:"namespaces"`
}

type namespaces struct {
	Users   []namespace `yaml:"users"`
	Aliases []namespace `yaml:"aliases"`
	Rooms   []namespace `yaml:"rooms"`
}

type namespace struct {
	Exclusive bool   `yaml:"exclusive"`
	Regex     string `yaml:"regex"`
}

// RegistrationYAML renders the appservice registration file for the
// homeserver. It contains both tokens. cfg must pass ValidateMatrix.
func RegistrationYAML(cfg config.Config) ([]byte, error) {
	p := regexp.QuoteMeta(cfg.MatrixPrefix)
	server := regexp.QuoteMeta(cfg.MatrixServerName)
	return yaml.Marshal(registration{
		ID:              cfg.MatrixPrefix,
		URL:             cfg.EffectiveMatrixAppserviceURL(),
		ASToken:         cfg.MatrixASToken,
		HSToken:         cfg.MatrixHSToken,
		SenderLocalpart: cfg.MatrixPrefix,
		Namespaces: namespaces{
			Users:   []namespace{{Exclusive: true, Regex: "^@" + p + "_" + idPattern + ":" + server + "$"}},
			Aliases: []namespace{{Exclusive: true, Regex: "^#" + p + "_(pod|bot)_" + idPattern + ":" + server + "$"}},
			Rooms:   []namespace{},
		},
	})
}

// BridgeBotID is the Matrix user ID of the bridge itself.
func BridgeBotID(cfg config.Config) string {
	return "@" + cfg.MatrixPrefix + ":" + cfg.MatrixServerName
}

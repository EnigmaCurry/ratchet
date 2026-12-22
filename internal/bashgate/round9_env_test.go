package bashgate

import "testing"

// TestConfigVariablesOfTabledProgramsAsk: a variable that points a tabled
// program at settings, plugins, a helper program or a file to write.
func TestConfigVariablesOfTabledProgramsAsk(t *testing.T) {
	for _, name := range []string{
		"SYSTEM_WGETRC", "WGETRC", "NETRC",
		"CURL_HOME", "CURL_CA_BUNDLE", "CURL_SSL_BACKEND", "SSLKEYLOGFILE", "SSL_CERT_FILE", "SSL_CERT_DIR", "QLOGDIR",
		"GNUTLS_SYSTEM_PRIORITY_FILE", "OPENSSL_CONF", "OPENSSL_MODULES", "KRB5_CONFIG", "KRB5_TRACE", "KRB5CCNAME", "SASL_PATH", "LDAPCONF", "LDAPRC",
		"GIT_CONFIG", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS", "GIT_SSH", "GIT_SSH_COMMAND",
		"GIT_ASKPASS", "GIT_EXTERNAL_DIFF", "GIT_EXEC_PATH", "GIT_DIR", "GIT_PAGER", "GIT_PROXY_COMMAND", "GIT_ALLOW_PROTOCOL", "GIT_TRACE",
		"LESS", "LESSOPEN", "LESSKEYIN", "LESSHISTFILE", "PAGER",
		"RSYNC_RSH", "RSYNC_CONNECT_PROG", "RSYNC_PROXY", "TAR_OPTIONS", "TAR_RSH", "TAPE", "GZIP",
		"SSH_ASKPASS", "SSH_ASKPASS_REQUIRE", "SSH_SK_PROVIDER", "SSH_SK_HELPER", "SSH_AUTH_SOCK", "SUDO_ASKPASS",
		"KUBECONFIG", "KUBECTL_EXTERNAL_DIFF", "TF_CLI_CONFIG_FILE", "TF_CLI_ARGS", "TERRAFORM_CONFIG",
		"DIGITALOCEAN_ACCESS_TOKEN", "DIGITALOCEAN_API_URL", "XDG_CONFIG_HOME", "HOME", "PATH", "LD_PRELOAD",
	} {
		for _, form := range []string{name + "=x true", name + "=x; true", "export " + name + "=x", name + `="$X" true`} {
			if dec := evalHuman(t, noRulesPolicy(), form); dec.Action != ActionAsk || !dec.Opaque {
				t.Errorf("%q ran without asking", form)
			}
		}
	}
	for _, name := range []string{"FOO", "DEBUG", "LANG", "LC_ALL", "PORT", "TERM", "WIDGET", "E", "TAPES"} {
		if dec := evalHuman(t, noRulesPolicy(), name+"=x true"); dec.Action != ActionAllow {
			t.Errorf("%s=x asks: %s", name, dec.Reason)
		}
	}
}

// TestSubstitutionReadsTheSameInput: a command substitution inside a statement
// with piped or redirected input reads that input.
func TestSubstitutionReadsTheSameInput(t *testing.T) {
	checkGateCases(t, []gateCase{
		{`{ X=$(python3 /dev/stdin); } <<< 'code'`, ActionAsk},
		{"{ X=$(python3 /dev/stdin); } <<'E'\ncode\nE", ActionAsk},
		{`(X=$(python3 /dev/stdin)) <<< 'code'`, ActionAsk},
		{`{ echo "$(python3 /dev/stdin)"; } < f`, ActionAsk},
		{"{ X=`python3 /dev/stdin`; } <<< 'code'", ActionAsk},
		{`{ X=$(python3 /dev/fd/3); } 3<<< 'code'`, ActionAsk},
		{`{ X=$({ Y=$(python3 /dev/stdin); }); } <<< 'code'`, ActionAsk},
		{`case $(python3 /dev/stdin) in a) ;; esac <<< 'code'`, ActionAsk},
		{`for x in $(python3 /dev/stdin); do :; done <<< 'code'`, ActionAsk},
		{`{ :; } <<< 'code' < "$(python3 /dev/stdin)"`, ActionAsk},
		{`echo code | X=$(python3 /dev/stdin)`, ActionAsk},
		{`echo '!id' | X=$(sftp host)`, ActionAsk},
		{`{ X=$(sftp host); } <<< '!id'`, ActionAsk},
		{`export X=1; { export Y=$(sftp host); } <<< '!id'`, ActionAsk},
		{`X=$(sftp host)`, ActionAllow},
		{`X=$(python3 f.py)`, ActionAllow},
		{`{ :; } <<< x; X=$(sftp host)`, ActionAllow}, // the input ends with its statement
	})
}

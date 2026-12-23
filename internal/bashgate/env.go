package bashgate

import "strings"

// ---------------------------------------------------------------------------
// Variables that can change what a program runs, reads or connects to
//
// Setting one of them asks. The list goes by family, because new variables
// keep appearing in families. It cannot name every variable of every program:
// see "known residuals" in docs/design.md.
// ---------------------------------------------------------------------------

var execEnvNames = envSet(
	// the shell and the C library
	"PATH HOME ENV IFS PROMPT_COMMAND CDPATH GLOBIGNORE EXECIGNORE FIGNORE HISTFILE HISTCONTROL POSIXLY_CORRECT SHELLOPTS BASHOPTS PS0 PS1 PS2 PS4 FPATH ZDOTDIR SHELL PWD OLDPWD OPTIND",
	"GCONV_PATH LOCPATH NLSPATH HOSTALIASES RESOLV_HOST_CONF LOCALDOMAIN RES_OPTIONS TZDIR GLIBC_TUNABLES TMPDIR TEMP TMP TERMINFO TERMCAP TERMINFO_DIRS INPUTRC",
	// programs started by other programs
	"BROWSER EDITOR VISUAL PAGER MANPAGER MANOPT MANPATH MANROFFOPT GROFF_NO_SGR MAILCAP MAILCAPS NETRC GNUPGHOME SYSTEM_WGETRC GREP_OPTIONS",
	"TAPE",    // tar: default archive, HOST:FILE starts a remote shell
	"GZIP",    // gzip (tar -z): extra options
	"QLOGDIR", // curl: writes log files there
	"CVS_RSH", // git cvsimport and cvs
	"REGISTRY_AUTH_FILE STORAGE_OPTS STORAGE_DRIVER BUILDKIT_HOST BUILDX_CONFIG BUILDX_BUILDER", // podman and docker
	"VIMINIT EXINIT GVIMINIT VIMRUNTIME VIM MYVIMRC",
	// make, compilers and linkers
	"MAKEFLAGS MAKEFILES MAKELEVEL MFLAGS GNUMAKEFLAGS CC CXX CPP LD AR AS NM FC RANLIB STRIP OBJCOPY YACC LEX CFLAGS CXXFLAGS CPPFLAGS LDFLAGS LIBRARY_PATH CPATH GCC_EXEC_PREFIX COMPILER_PATH",
	// language runtimes
	"JDK_JAVA_OPTIONS _JAVA_OPTIONS CLASSPATH PHP_INI_SCAN_DIR PHPRC AWKPATH AWKLIBPATH",
)

// execEnvPrefixes are families by the start of the name.
var execEnvPrefixes = strings.Fields(
	"BASH_ LD_ DYLD_ MALLOC_ XDG_ SYSTEMD_ LUA_INIT LUA_PATH LUA_CPATH " +
		"GIT_ GH_ GLAB_ GITHUB_ GITLAB_ SVN_ HG " +
		"SSH_ RSYNC_ CURL_ WGET TAR_ ZIPOPT ZIPINFO UNZIP XZ_ ZSTD_ BZIP2 LESS MOST_ " +
		"SSL GNUTLS_ OPENSSL_ KRB5 SASL_ LDAP P11_ PKCS11 " + // SSLKEYLOGFILE writes a file, SSL_CERT_* replace the trusted roots
		"TF_ TERRAFORM_ TERRAGRUNT_ KUBE HELM_ DOCKER_ COMPOSE_ CONTAINER BUILDAH_ PODMAN_ AWS_ GOOGLE_ CLOUDSDK_ AZURE_ DIGITALOCEAN_ VAULT_ PACKER_ PULUMI_ ANSIBLE_ " +
		"PYTHON PIP_ PIPX_ PIPENV_ UV_ POETRY_ CONDA_ VIRTUAL_ENV PERL RUBY BUNDLE_ GEM_ RAKE COMPOSER_ " +
		"NODE_ NPM_ YARN_ PNPM_ COREPACK_ BUN_ DENO_ GO CARGO_ RUST JAVA_ MAVEN_ MVN_ GRADLE_ SBT_ DOTNET_ NUGET_ MSBUILD " +
		"CMAKE_ CTEST_ PKG_CONFIG MESON NINJA_ CCACHE_ DISTCC_ SCCACHE_ " +
		"PG PSQL MYSQL_ MARIADB_ REDISCLI_ SQLITE_ BORG_ RESTIC_ RCLONE_ RSH " +
		"RIPGREP_ FD_ FDFIND_ FFREPORT ESLINT_ " + // options from a file, a log file
		"NVIM VIM_ EMACS MISE_ ASDF_ DIRENV_ NIX_ HOMEBREW_ DEBIAN_ DPKG_ APT_ PAM_ SUDO_")

var execEnvSuffixes = strings.Fields("_ASKPASS _PROXY _PAGER _EDITOR _BROWSER _PRELOAD _PASSWORD_COMMAND _RSH")

func envSet(lists ...string) map[string]bool {
	set := map[string]bool{}
	for _, l := range lists {
		for _, n := range strings.Fields(l) {
			set[n] = true
		}
	}
	return set
}

// isExecEnvVar reports whether setting name asks. The locale variables LC_* and
// LANG, and TERM, stay plain.
func isExecEnvVar(name string) bool {
	n := strings.TrimSpace(name)
	if n == "_" || execEnvNames[n] {
		return true
	}
	if up := strings.ToUpper(n); isLowerCaseFamily(up) {
		n = up
	}
	for _, pre := range execEnvPrefixes {
		if strings.HasPrefix(n, pre) {
			return true
		}
	}
	for _, suf := range execEnvSuffixes {
		if strings.HasSuffix(n, suf) {
			return true
		}
	}
	return false
}

// isLowerCaseFamily is true for the families whose lower-case names count too.
// Others would catch ordinary script variables such as go_version.
func isLowerCaseFamily(upper string) bool {
	return strings.HasPrefix(upper, "NPM_CONFIG_") || strings.HasPrefix(upper, "YARN_") || strings.HasPrefix(upper, "PNPM_CONFIG_") || strings.HasSuffix(upper, "_PROXY")
}

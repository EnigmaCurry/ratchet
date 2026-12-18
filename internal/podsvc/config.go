// Package podsvc parses and validates a Pod's services file,
// /workspace/etc/services.toml.
//
// The file is written by a bot (or by the owner by hand) inside the Pod and is
// treated as untrusted input: Parse enforces a size cap, counts, length caps on
// every string, a strict character set for names, and rejects unknown keys.
// Parsing is all-or-nothing: a file with any error yields no services and no
// views, so nothing from a half-valid file is ever started.
package podsvc

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

// Location of the services file inside the Pod.
const ConfigPath = "/workspace/etc/services.toml"

// LogDir is where each service's output is written inside the Pod.
const LogDir = "/workspace/var/log/services"

// Limits. They bound what one Pod's file can make Ratchet do or hold.
const (
	MaxFileBytes    = 64 << 10
	MaxServices     = 16
	MaxViews        = 32
	MaxNameLen      = 32
	MaxCommandBytes = 4096
	MaxArgs         = 64
	MaxArgvBytes    = 16 << 10
	MaxEnvVars      = 64
	MaxEnvNameLen   = 64
	MaxEnvValueLen  = 4096
	MaxEnvBytes     = 32 << 10
	MaxCwdLen       = 512
	MaxViewPathLen  = 1024
	MaxTitleLen     = 128
	maxErrors       = 20

	// MaxNesting and MaxDotsPerLine bound the input before the TOML decoder
	// sees it. The decoder's cost is quadratic in the parts of one dotted key
	// or table header (a 64 KiB "[a.a.….a]" took 5 s and 12 GB); the schema
	// needs one dot ("[service.env]" or "env.NAME = ..."). Measured with
	// these limits on 64 KiB inputs, the worst construct (many 4-dot headers)
	// decodes in under 0.1 s and 20 MB; see TestParseBounded.
	MaxNesting     = 8
	MaxDotsPerLine = 4
)

// parseSem lets at most two decodes run at once, so many Pods reloading
// together cannot multiply the decoder's peak memory.
var parseSem = make(chan struct{}, 2)

// Restart policies.
const (
	RestartNo        = "no"
	RestartOnFailure = "on-failure"
	RestartAlways    = "always"
)

// View modes.
const (
	ViewModeIframe = "iframe"
	ViewModeChrome = "chrome"
)

var (
	nameRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Service is one validated [[service]] entry.
type Service struct {
	Name string `json:"name"`
	// Shell is the command string run by bash -c. Exactly one of Shell and
	// Argv is set.
	Shell     string            `json:"shell,omitempty"`
	Argv      []string          `json:"argv,omitempty"`
	Cwd       string            `json:"cwd"`
	Env       map[string]string `json:"-"`
	Port      int               `json:"port,omitempty"`
	Restart   string            `json:"restart"`
	Autostart bool              `json:"autostart"`
}

// EnvNames returns the service's environment variable names, sorted. The API
// shows names only: values may hold secrets.
func (s Service) EnvNames() []string {
	out := make([]string, 0, len(s.Env))
	for k := range s.Env {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Equal reports whether two services would run the same way. Reload leaves a
// running service alone when its definition is Equal to the new one.
func (s Service) Equal(o Service) bool {
	if s.Name != o.Name || s.Shell != o.Shell || s.Cwd != o.Cwd || s.Port != o.Port ||
		s.Restart != o.Restart || s.Autostart != o.Autostart ||
		len(s.Argv) != len(o.Argv) || len(s.Env) != len(o.Env) {
		return false
	}
	for i := range s.Argv {
		if s.Argv[i] != o.Argv[i] {
			return false
		}
	}
	for k, v := range s.Env {
		if ov, ok := o.Env[k]; !ok || ov != v {
			return false
		}
	}
	return true
}

// SameRun reports whether two services run the same process (same command,
// cwd and environment), ignoring the supervisor-only fields restart,
// autostart and port.
func (s Service) SameRun(o Service) bool {
	a, b := s, o
	a.Restart, b.Restart = "", ""
	a.Autostart, b.Autostart = false, false
	a.Port, b.Port = 0, 0
	return a.Equal(b)
}

// View is one validated [[view]] entry: a page the UI may open full-frame.
// Port is resolved from Service when the view names one.
type View struct {
	Name    string `json:"name"`
	Service string `json:"service,omitempty"`
	Port    int    `json:"port"`
	Path    string `json:"path"`
	Mode    string `json:"mode"`
	Title   string `json:"title,omitempty"`
}

// Config is a validated services file.
type Config struct {
	Services []Service `json:"services"`
	Views    []View    `json:"views"`
}

// Service returns the named service.
func (c Config) Service(name string) (Service, bool) {
	for _, s := range c.Services {
		if s.Name == name {
			return s, true
		}
	}
	return Service{}, false
}

// ParseError lists every problem found in a file (up to a cap).
type ParseError struct {
	Problems []string
}

func (e *ParseError) Error() string {
	if len(e.Problems) == 1 {
		return ConfigPath + ": " + e.Problems[0]
	}
	return ConfigPath + ": " + strings.Join(e.Problems, "; ")
}

type rawFile struct {
	Service []rawService `toml:"service"`
	View    []rawView    `toml:"view"`
}

type rawService struct {
	Name      *string        `toml:"name"`
	Command   any            `toml:"command"`
	Cwd       *string        `toml:"cwd"`
	Env       map[string]any `toml:"env"`
	Port      *int64         `toml:"port"`
	Restart   *string        `toml:"restart"`
	Autostart *bool          `toml:"autostart"`
}

type rawView struct {
	Name    *string `toml:"name"`
	Service *string `toml:"service"`
	Port    *int64  `toml:"port"`
	Path    *string `toml:"path"`
	Mode    *string `toml:"mode"`
	Title   *string `toml:"title"`
}

type problems struct{ list []string }

func (p *problems) add(format string, args ...any) {
	if len(p.list) < maxErrors {
		// Problems quote the file: one line, capped and cleaned.
		p.list = append(p.list, cleanText(firstLine(fmt.Sprintf(format, args...))))
	} else if len(p.list) == maxErrors {
		p.list = append(p.list, "too many errors")
	}
}

// Parse validates data as a services file. A nil error means every entry is
// valid. An empty file is a valid file with no services and no views.
func Parse(data []byte) (Config, error) {
	if len(data) > MaxFileBytes {
		return Config{}, &ParseError{Problems: []string{fmt.Sprintf("file is larger than %d bytes", MaxFileBytes)}}
	}
	if !utf8.Valid(data) {
		return Config{}, &ParseError{Problems: []string{"file is not valid UTF-8"}}
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return Config{}, &ParseError{Problems: []string{"file contains a NUL byte"}}
	}
	shape := scanShape(data)
	if shape.depth > MaxNesting {
		return Config{}, &ParseError{Problems: []string{"file nests arrays or tables too deeply"}}
	}
	if shape.dots > MaxDotsPerLine {
		return Config{}, &ParseError{Problems: []string{fmt.Sprintf("line %d: too many dotted key parts (at most %d dots per line outside strings)", shape.dotsLine, MaxDotsPerLine)}}
	}
	parseSem <- struct{}{}
	defer func() { <-parseSem }()
	var raw rawFile
	md, err := toml.NewDecoder(bytes.NewReader(data)).Decode(&raw)
	if err != nil {
		return Config{}, &ParseError{Problems: []string{tomlErrorText(err)}}
	}
	var p problems
	for _, k := range md.Undecoded() {
		p.add("unknown key %q", k.String())
	}
	if len(raw.Service) > MaxServices {
		p.add("too many services (%d, at most %d)", len(raw.Service), MaxServices)
	}
	if len(raw.View) > MaxViews {
		p.add("too many views (%d, at most %d)", len(raw.View), MaxViews)
	}
	if len(p.list) > 0 {
		return Config{}, &ParseError{Problems: p.list}
	}

	var cfg Config
	seen := map[string]bool{}
	for i, rs := range raw.Service {
		s, ok := validateService(&p, i, rs)
		if !ok {
			continue
		}
		if seen[s.Name] {
			p.add("service %q: duplicate name", s.Name)
			continue
		}
		seen[s.Name] = true
		cfg.Services = append(cfg.Services, s)
	}
	seenView := map[string]bool{}
	for i, rv := range raw.View {
		v, ok := validateView(&p, i, rv, cfg)
		if !ok {
			continue
		}
		if seenView[v.Name] {
			p.add("view %q: duplicate name", v.Name)
			continue
		}
		seenView[v.Name] = true
		cfg.Views = append(cfg.Views, v)
	}
	if len(p.list) > 0 {
		return Config{}, &ParseError{Problems: p.list}
	}
	if cfg.Services == nil {
		cfg.Services = []Service{}
	}
	if cfg.Views == nil {
		cfg.Views = []View{}
	}
	return cfg, nil
}

func validateService(p *problems, i int, rs rawService) (Service, bool) {
	label := fmt.Sprintf("service #%d", i+1)
	ok := true
	var s Service
	if rs.Name == nil {
		p.add("%s: name is required", label)
		ok = false
	} else if !ValidName(*rs.Name) {
		p.add("%s: name %s must match [a-z0-9][a-z0-9_-]{0,31}", label, quoteShort(*rs.Name))
		ok = false
	} else {
		s.Name = *rs.Name
		label = fmt.Sprintf("service %q", s.Name)
	}

	switch c := rs.Command.(type) {
	case nil:
		p.add("%s: command is required", label)
		ok = false
	case string:
		if strings.TrimSpace(c) == "" {
			p.add("%s: command is empty", label)
			ok = false
		} else if len(c) > MaxCommandBytes {
			p.add("%s: command is longer than %d bytes", label, MaxCommandBytes)
			ok = false
		} else if strings.ContainsRune(c, 0) {
			p.add("%s: command contains a NUL character", label)
			ok = false
		} else {
			s.Shell = c
		}
	case []any:
		if len(c) == 0 {
			p.add("%s: command list is empty", label)
			ok = false
			break
		}
		if len(c) > MaxArgs {
			p.add("%s: command has more than %d arguments", label, MaxArgs)
			ok = false
			break
		}
		total := 0
		argv := make([]string, 0, len(c))
		for j, a := range c {
			str, isStr := a.(string)
			if !isStr {
				p.add("%s: command[%d] is not a string", label, j)
				ok = false
				break
			}
			if strings.ContainsRune(str, 0) {
				p.add("%s: command[%d] contains a NUL character", label, j)
				ok = false
				break
			}
			total += len(str)
			argv = append(argv, str)
		}
		if ok && argv[0] == "" {
			p.add("%s: command[0] is empty", label)
			ok = false
		}
		if ok && total > MaxArgvBytes {
			p.add("%s: command arguments are longer than %d bytes in all", label, MaxArgvBytes)
			ok = false
		}
		if ok {
			s.Argv = argv
		}
	default:
		p.add("%s: command must be a string or a list of strings", label)
		ok = false
	}

	s.Cwd = "/workspace"
	if rs.Cwd != nil {
		cwd, err := cleanCwd(*rs.Cwd)
		if err != nil {
			p.add("%s: cwd %v", label, err)
			ok = false
		} else {
			s.Cwd = cwd
		}
	}

	if len(rs.Env) > MaxEnvVars {
		p.add("%s: env has more than %d variables", label, MaxEnvVars)
		ok = false
	} else if len(rs.Env) > 0 {
		s.Env = make(map[string]string, len(rs.Env))
		total := 0
		keys := make([]string, 0, len(rs.Env))
		for k := range rs.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if len(k) > MaxEnvNameLen || !envNameRe.MatchString(k) {
				p.add("%s: env name %s must match [A-Za-z_][A-Za-z0-9_]* (at most %d characters)", label, quoteShort(k), MaxEnvNameLen)
				ok = false
				continue
			}
			if strings.HasPrefix(strings.ToUpper(k), "RATCHET_") {
				p.add("%s: env name %q is reserved (RATCHET_ prefix)", label, k)
				ok = false
				continue
			}
			v, isStr := rs.Env[k].(string)
			if !isStr {
				p.add("%s: env %s must be a string", label, k)
				ok = false
				continue
			}
			if len(v) > MaxEnvValueLen {
				p.add("%s: env %s is longer than %d bytes", label, k, MaxEnvValueLen)
				ok = false
				continue
			}
			if strings.ContainsRune(v, 0) {
				p.add("%s: env %s contains a NUL character", label, k)
				ok = false
				continue
			}
			total += len(k) + len(v) + 2
			s.Env[k] = v
		}
		if total > MaxEnvBytes {
			p.add("%s: env is larger than %d bytes in all", label, MaxEnvBytes)
			ok = false
		}
	}

	if rs.Port != nil {
		if *rs.Port < 1 || *rs.Port > 65535 {
			p.add("%s: port must be 1-65535", label)
			ok = false
		} else {
			s.Port = int(*rs.Port)
		}
	}

	s.Restart = RestartOnFailure
	if rs.Restart != nil {
		switch *rs.Restart {
		case RestartNo, RestartOnFailure, RestartAlways:
			s.Restart = *rs.Restart
		default:
			p.add("%s: restart must be \"no\", \"on-failure\" or \"always\"", label)
			ok = false
		}
	}
	s.Autostart = true
	if rs.Autostart != nil {
		s.Autostart = *rs.Autostart
	}
	return s, ok
}

func validateView(p *problems, i int, rv rawView, cfg Config) (View, bool) {
	label := fmt.Sprintf("view #%d", i+1)
	ok := true
	var v View
	if rv.Name == nil {
		p.add("%s: name is required", label)
		ok = false
	} else if !ValidName(*rv.Name) {
		p.add("%s: name %s must match [a-z0-9][a-z0-9_-]{0,31}", label, quoteShort(*rv.Name))
		ok = false
	} else {
		v.Name = *rv.Name
		label = fmt.Sprintf("view %q", v.Name)
	}

	switch {
	case rv.Service != nil && rv.Port != nil:
		p.add("%s: give either service or port, not both", label)
		ok = false
	case rv.Service != nil:
		svc, found := cfg.Service(*rv.Service)
		if !ValidName(*rv.Service) || !found {
			p.add("%s: service %s is not declared (or is invalid)", label, quoteShort(*rv.Service))
			ok = false
		} else if svc.Port == 0 {
			p.add("%s: service %q has no port", label, svc.Name)
			ok = false
		} else {
			v.Service = svc.Name
			v.Port = svc.Port
		}
	case rv.Port != nil:
		if *rv.Port < 1 || *rv.Port > 65535 {
			p.add("%s: port must be 1-65535", label)
			ok = false
		} else {
			v.Port = int(*rv.Port)
		}
	default:
		p.add("%s: service or port is required", label)
		ok = false
	}

	v.Path = "/"
	if rv.Path != nil {
		if err := checkViewPath(*rv.Path); err != nil {
			p.add("%s: path %v", label, err)
			ok = false
		} else {
			v.Path = *rv.Path
		}
	}

	v.Mode = ViewModeIframe
	if rv.Mode != nil {
		switch *rv.Mode {
		case ViewModeIframe, ViewModeChrome:
			v.Mode = *rv.Mode
		default:
			p.add("%s: mode must be \"iframe\" or \"chrome\"", label)
			ok = false
		}
	}

	if rv.Title != nil {
		t := *rv.Title
		if utf8.RuneCountInString(t) > MaxTitleLen {
			p.add("%s: title is longer than %d characters", label, MaxTitleLen)
			ok = false
		} else if hasControl(t) {
			p.add("%s: title contains control characters", label)
			ok = false
		} else {
			v.Title = t
		}
	}
	return v, ok
}

// ValidName reports whether s is a valid service or view name.
func ValidName(s string) bool { return nameRe.MatchString(s) }

func cleanCwd(raw string) (string, error) {
	if len(raw) > MaxCwdLen {
		return "", fmt.Errorf("is longer than %d bytes", MaxCwdLen)
	}
	if hasControl(raw) {
		return "", errors.New("contains control characters")
	}
	if !strings.HasPrefix(raw, "/") {
		return "", errors.New("must be an absolute path inside /workspace")
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", errors.New("must not contain \"..\"")
		}
	}
	c := path.Clean(raw)
	if c != "/workspace" && !strings.HasPrefix(c, "/workspace/") {
		return "", errors.New("must be inside /workspace")
	}
	return c, nil
}

func checkViewPath(p string) error {
	if len(p) > MaxViewPathLen {
		return fmt.Errorf("is longer than %d bytes", MaxViewPathLen)
	}
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.HasPrefix(p, "/\\") {
		return errors.New("must start with a single \"/\" (no scheme or host)")
	}
	if strings.ContainsAny(p, "\\") {
		return errors.New("must not contain a backslash")
	}
	if hasControl(p) || strings.ContainsAny(p, " \t") {
		return errors.New("must not contain spaces or control characters")
	}
	return nil
}

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return true
		}
	}
	return false
}

func quoteShort(s string) string {
	if len(s) > 40 {
		s = s[:40] + "..."
	}
	return fmt.Sprintf("%q", s)
}

// tomlErrorText renders a decode error as one line, with its position.
func tomlErrorText(err error) string {
	var pe toml.ParseError
	if errors.As(err, &pe) {
		msg := pe.Message
		if msg == "" {
			msg = pe.Error()
		}
		return fmt.Sprintf("line %d: %s", pe.Position.Line, cleanText(firstLine(msg)))
	}
	return cleanText(firstLine(err.Error()))
}

// cleanText replaces control characters (the decoder may quote raw input in
// its messages) so an error is safe to show and log.
func cleanText(s string) string {
	s = strings.ToValidUTF8(s, "?")
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}

type shapeInfo struct {
	depth    int // deepest [ / { nesting outside strings and comments
	dots     int // most dots on one line outside strings and comments
	dotsLine int // the line with the most dots (1-based)
}

// scanShape measures, in one linear pass, the nesting depth and the dots per
// line outside strings and comments. TOML keys and headers cannot span lines,
// so the dots on a line bound the parts of any key on it.
func scanShape(data []byte) shapeInfo {
	var sh shapeInfo
	depth := 0
	line, lineDots := 1, 0
	inComment := false
	var quote byte
	triple := false
	endLine := func() {
		if lineDots > sh.dots {
			sh.dots, sh.dotsLine = lineDots, line
		}
		line++
		lineDots = 0
	}
	for i := 0; i < len(data); i++ {
		c := data[i]
		if inComment {
			if c == '\n' {
				inComment = false
				endLine()
			}
			continue
		}
		if quote != 0 {
			if c == '\n' {
				endLine()
			}
			if quote == '"' && c == '\\' {
				if i+1 < len(data) && data[i+1] == '\n' {
					endLine()
				}
				i++
				continue
			}
			if c == quote {
				if triple {
					if i+2 < len(data) && data[i+1] == quote && data[i+2] == quote {
						i += 2
						quote, triple = 0, false
					}
				} else {
					quote = 0
				}
			} else if c == '\n' && !triple {
				quote = 0
			}
			continue
		}
		switch c {
		case '#':
			inComment = true
		case '"', '\'':
			quote = c
			if i+2 < len(data) && data[i+1] == c && data[i+2] == c {
				triple = true
				i += 2
			}
		case '[', '{':
			depth++
			if depth > sh.depth {
				sh.depth = depth
			}
		case ']', '}':
			if depth > 0 {
				depth--
			}
		case '.':
			lineDots++
		case '\n':
			endLine()
		}
	}
	endLine()
	return sh
}

package actor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/google/uuid"
)

// ---------------------------------------------------------------------------
// Path & name validation
// ---------------------------------------------------------------------------

// resolveSecretPath resolves rawPath relative to the bot's DefaultCwd (default
// "/workspace"), cleans it, and requires it to be strictly inside /workspace and
// outside the reserved /workspace/.ratchet tree.
func resolveSecretPath(bot model.Bot, rawPath string) (string, error) {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return "", fmt.Errorf("path is required")
	}
	if !strings.HasPrefix(rawPath, "/") {
		base := bot.DefaultCwd
		if base == "" {
			base = "/workspace"
		}
		rawPath = filepath.Join(base, rawPath)
	}
	clean := filepath.Clean(rawPath)
	if clean == "/workspace" || !strings.HasPrefix(clean, "/workspace/") {
		return "", fmt.Errorf("path must be inside /workspace (not the root)")
	}
	if clean == "/workspace/.ratchet" || strings.HasPrefix(clean, "/workspace/.ratchet/") {
		return "", fmt.Errorf("path must stay inside /workspace")
	}
	return clean, nil
}

// isValidEnvFileName reports whether a path's base filename is an acceptable
// dotenv filename: ".env", ".env.<name>", or "<name>.env" (case-insensitive
// suffix), but never a bare ".env" extension-less sibling like "config.json".
func isValidEnvFileName(path string) bool {
	base := filepath.Base(path)
	if base == ".env" {
		return true
	}
	if strings.HasPrefix(base, ".env.") && len(base) > len(".env.") {
		return true
	}
	if strings.HasSuffix(strings.ToLower(base), ".env") && len(base) > len(".env") {
		return true
	}
	return false
}

var envVarNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// isValidEnvVarName reports whether v is a valid dotenv/shell variable name.
func isValidEnvVarName(v string) bool {
	return envVarNameRe.MatchString(v)
}

// ---------------------------------------------------------------------------
// .env validation & lossless upsert
// ---------------------------------------------------------------------------

// dotenvAssignRe matches an assignment line: optional leading whitespace,
// optional `export`, the variable name, optional horizontal whitespace, `=`,
// then the (unparsed) value.
var dotenvAssignRe = regexp.MustCompile(`^[ \t]*(export[ \t]+)?([A-Za-z_][A-Za-z0-9_]*)[ \t]*=(.*)$`)

// dotenvBareValueRe matches a value that is safe to emit unquoted.
var dotenvBareValueRe = regexp.MustCompile(`^[A-Za-z0-9._:/@-]+$`)

// splitDotenvLines splits raw into lines, handling both \n and \r\n, without
// dropping trailing empty lines (which are significant for verbatim round-trip).
func splitDotenvLines(raw []byte) []string {
	s := string(raw)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Split(s, "\n")
}

// isDotenvComment reports whether line is a comment after optional leading
// spaces/tabs.
func isDotenvComment(line string) bool {
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ' ', '\t':
			continue
		case '#':
			return true
		default:
			return false
		}
	}
	return false
}

// dotenvQuoteClosed reports whether a value that begins with a single or double
// quote has its closing quote on the accumulated value (with backslash escaping
// inside double-quoted strings).
func dotenvQuoteClosed(val string) bool {
	if len(val) == 0 {
		return true
	}
	q := val[0]
	if q != '"' && q != '\'' {
		return true
	}
	escaped := false
	for i := 1; i < len(val); i++ {
		c := val[i]
		if q == '"' {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
		}
		if c == q {
			return true
		}
	}
	return false
}

// validateAndInspectDotenv parses a dotenv file's syntax line by line and
// returns the set of defined variable names. It rejects binary (NUL), oversized
// files, and any non-blank/non-comment line that fails the dotenv grammar,
// naming only the offending line number (never the line contents).
func validateAndInspectDotenv(path string, raw []byte) (map[string]bool, error) {
	if bytes.IndexByte(raw, 0) >= 0 {
		return nil, fmt.Errorf("existing file contains binary NUL bytes and is not a valid .env file")
	}
	if len(raw) > 1<<20 {
		return nil, fmt.Errorf("existing .env file exceeds 1 MiB")
	}
	definedVars := map[string]bool{}
	lines := splitDotenvLines(raw)
	for i := 0; i < len(lines); i++ {
		lineNum := i + 1
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			continue
		}
		if isDotenvComment(line) {
			continue
		}
		m := dotenvAssignRe.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("%s is not a valid .env file (invalid dotenv syntax on line %d)", path, lineNum)
		}
		definedVars[m[2]] = true
		value := strings.TrimLeft(m[3], " \t")
		if len(value) > 0 && (value[0] == '"' || value[0] == '\'') && !dotenvQuoteClosed(value) {
			// Consume continuation lines until the closing quote.
			for i+1 < len(lines) {
				i++
				value += "\n" + lines[i]
				if dotenvQuoteClosed(value) {
					break
				}
			}
			if !dotenvQuoteClosed(value) {
				return nil, fmt.Errorf("%s is not a valid .env file (unclosed quoted value starting on line %d)", path, lineNum)
			}
		}
	}
	return definedVars, nil
}

// formatDotenvAssignment renders varName=val as a single dotenv line: bare when
// the value is non-empty and composed solely of safe bytes, otherwise a
// double-quoted value with \, ", $, `, \n, \r and \t escaped.
func formatDotenvAssignment(varName, val string) string {
	if val != "" && dotenvBareValueRe.MatchString(val) {
		return varName + "=" + val
	}
	var b strings.Builder
	b.WriteString(varName)
	b.WriteString(`="`)
	for i := 0; i < len(val); i++ {
		switch val[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '$':
			b.WriteString(`\$`)
		case '`':
			b.WriteString("\\`")
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteByte(val[i])
		}
	}
	b.WriteString(`"`)
	return b.String()
}

// upsertDotenvVar returns existing with varName set to secretVal, preserving all
// comments, blank lines, and unrelated variable lines verbatim. An existing
// assignment (including any multiline quoted span) is replaced in place;
// otherwise the new assignment is appended (with a separating newline first if
// the file does not already end in one).
func upsertDotenvVar(existing []byte, varName, secretVal string) ([]byte, error) {
	lines := splitDotenvLines(existing)
	var out []string
	replaced := false
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		m := dotenvAssignRe.FindStringSubmatch(line)
		if m != nil && m[2] == varName {
			value := strings.TrimLeft(m[3], " \t")
			if len(value) > 0 && (value[0] == '"' || value[0] == '\'') && !dotenvQuoteClosed(value) {
				for i+1 < len(lines) {
					i++
					value += "\n" + lines[i]
					if dotenvQuoteClosed(value) {
						break
					}
				}
			}
			out = append(out, formatDotenvAssignment(varName, secretVal))
			replaced = true
			continue
		}
		out = append(out, line)
	}
	joined := strings.Join(out, "\n")
	if !replaced {
		if len(existing) > 0 && existing[len(existing)-1] != '\n' {
			joined += "\n"
		}
		joined += formatDotenvAssignment(varName, secretVal) + "\n"
		return []byte(joined), nil
	}
	return []byte(joined), nil
}

// ---------------------------------------------------------------------------
// Secret / alert tool implementations
// ---------------------------------------------------------------------------

// secretAccessor narrows the engine sandbox to the optional secret capability.
func (e *Engine) secretAccessor() model.SecretWorkspaceAccessor {
	if sa, ok := e.deps.Sandbox.(model.SecretWorkspaceAccessor); ok {
		return sa
	}
	return nil
}

func (e *Engine) toolRequestSecretFile(tc *toolCtx, args map[string]any) (string, error) {
	name := strings.TrimSpace(strArg(args, "name"))
	desc := strings.TrimSpace(strArg(args, "description"))
	if name == "" {
		return "", fmt.Errorf("name is required")
	}
	if desc == "" {
		return "", fmt.Errorf("description is required")
	}
	cleanPath, err := resolveSecretPath(tc.bot, strArg(args, "path"))
	if err != nil {
		return "", err
	}
	overwrite := boolArg(args, "overwrite", false)
	trailingNewline := boolArg(args, "trailing_newline", false)

	acc := e.secretAccessor()
	if acc == nil {
		return "", fmt.Errorf("secret input is unavailable in this sandbox")
	}
	info, err := acc.InspectSecretTarget(tc.ctx, tc.pod, cleanPath)
	if err != nil {
		return "", err
	}
	if info.IsDir {
		return "", fmt.Errorf("path %s is an existing directory", cleanPath)
	}
	if info.Exists && !info.IsRegular {
		return "", fmt.Errorf("path %s is not a regular file", cleanPath)
	}
	if info.Exists && !overwrite {
		return "", fmt.Errorf("file %s already exists (%d bytes); pass overwrite=true if you intend to replace it", cleanPath, info.Size)
	}
	if !info.Writable {
		return "", fmt.Errorf("path %s is not writable by sandbox user", cleanPath)
	}

	prompt := &model.SecretPrompt{
		ID:              "sec-" + uuid.NewString()[:8],
		Kind:            "file",
		Name:            name,
		Description:     desc,
		Path:            cleanPath,
		Overwrite:       overwrite,
		TrailingNewline: trailingNewline,
		FileExists:      info.Exists,
		OriginNonHuman:  !tc.wakeSource.HumanStarted,
		OriginHop:       tc.hop,
		OriginChainID:   tc.chainID,
	}
	if tc.requester.botID != "" {
		prompt.OriginRequester = &model.BashApprovalRequester{
			BotID:   tc.requester.botID,
			PodID:   tc.requester.podID,
			ChainID: tc.requester.chainID,
			Hop:     tc.requester.hop,
			TaskID:  tc.requester.taskID,
		}
	}
	tc.secretOut = prompt
	b, err := json.Marshal(tc.secretOut)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (e *Engine) toolRequestSecretEnv(tc *toolCtx, args map[string]any) (string, error) {
	varName := strings.TrimSpace(strArg(args, "var_name"))
	desc := strings.TrimSpace(strArg(args, "description"))
	if varName == "" {
		return "", fmt.Errorf("var_name is required")
	}
	if !isValidEnvVarName(varName) {
		return "", fmt.Errorf("invalid var_name %q (must match ^[A-Za-z_][A-Za-z0-9_]*$)", varName)
	}
	if desc == "" {
		return "", fmt.Errorf("description is required")
	}
	cleanPath, err := resolveSecretPath(tc.bot, strArg(args, "path"))
	if err != nil {
		return "", err
	}
	if !isValidEnvFileName(cleanPath) {
		return "", fmt.Errorf("path %s is not a .env filename; use a .env filename (e.g. /workspace/.env) or request_secret_file for other files", cleanPath)
	}
	overwrite := boolArg(args, "overwrite", false)
	displayName := strings.TrimSpace(strArg(args, "name"))
	if displayName == "" {
		displayName = varName
	}

	acc := e.secretAccessor()
	if acc == nil {
		return "", fmt.Errorf("secret input is unavailable in this sandbox")
	}
	info, err := acc.InspectSecretTarget(tc.ctx, tc.pod, cleanPath)
	if err != nil {
		return "", err
	}
	if info.IsDir {
		return "", fmt.Errorf("path %s is an existing directory", cleanPath)
	}
	if info.Exists && !info.IsRegular {
		return "", fmt.Errorf("path %s is not a regular file", cleanPath)
	}
	if !info.Writable {
		return "", fmt.Errorf("path %s is not writable by sandbox user", cleanPath)
	}

	varExists := false
	if info.Exists {
		raw, rerr := e.deps.Sandbox.ReadFileBytes(tc.ctx, tc.pod, cleanPath, (1<<20)+1)
		if rerr != nil {
			return "", rerr
		}
		definedVars, verr := validateAndInspectDotenv(cleanPath, raw)
		for i := range raw {
			raw[i] = 0
		}
		if verr != nil {
			return "", verr
		}
		varExists = definedVars[varName]
		if varExists && !overwrite {
			return "", fmt.Errorf("variable %s is already defined in %s; pass overwrite=true if you intend to update it", varName, cleanPath)
		}
	}

	prompt := &model.SecretPrompt{
		ID:             "sec-" + uuid.NewString()[:8],
		Kind:           "env",
		Name:           displayName,
		Description:    desc,
		Path:           cleanPath,
		VarName:        varName,
		Overwrite:      overwrite,
		FileExists:     info.Exists,
		VarExists:      varExists,
		OriginNonHuman: !tc.wakeSource.HumanStarted,
		OriginHop:      tc.hop,
		OriginChainID:  tc.chainID,
	}
	if tc.requester.botID != "" {
		prompt.OriginRequester = &model.BashApprovalRequester{
			BotID:   tc.requester.botID,
			PodID:   tc.requester.podID,
			ChainID: tc.requester.chainID,
			Hop:     tc.requester.hop,
			TaskID:  tc.requester.taskID,
		}
	}
	tc.secretOut = prompt
	b, err := json.Marshal(tc.secretOut)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (e *Engine) toolFlagAlert(tc *toolCtx, args map[string]any) (string, error) {
	title := strings.TrimSpace(strArg(args, "title"))
	msgText := strings.TrimSpace(strArg(args, "message"))
	if title == "" {
		return "", fmt.Errorf("title is required")
	}
	if msgText == "" {
		return "", fmt.Errorf("message is required")
	}
	severity := strings.TrimSpace(strArg(args, "severity"))
	if severity == "" {
		severity = "critical"
	}
	category := strings.TrimSpace(strArg(args, "category"))
	if category == "" {
		category = "secret_exposure"
	}
	alert := model.UserAlert{
		ID:        "al-" + uuid.NewString()[:8],
		Severity:  severity,
		Category:  category,
		Title:     title,
		Message:   msgText,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	tc.alertOut = &alert
	b, err := json.Marshal(alert)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ---------------------------------------------------------------------------
// SubmitSecret: resolve a pending secret request into the sandbox.
// ---------------------------------------------------------------------------

var secretIDAttrRe = regexp.MustCompile(`secret_id="([^"]+)"`)

func extractSecretID(content string) string {
	m := secretIDAttrRe.FindStringSubmatch(content)
	if m == nil {
		return ""
	}
	return m[1]
}

// SubmitSecret writes (or declines) a pending secret request. It never logs the
// submitted value and never persists it: for kind=="file" the value is streamed
// to a 0600 file, and for kind=="env" it is merged into a .env file (also 0600).
func (e *Engine) SubmitSecret(ctx context.Context, botID, sender string, req model.SecretSubmitRequest) (model.Message, error) {
	bot, err := e.deps.Store.GetBot(ctx, botID)
	if err != nil {
		return model.Message{}, err
	}
	pod, err := e.deps.Store.GetPod(ctx, bot.PodID)
	if err != nil {
		return model.Message{}, err
	}
	if e.isPodLocked(pod) {
		return model.Message{}, model.ErrPodLocked
	}
	if bot.Archived { // the bot could not be told, so nothing is written
		return model.Message{}, model.ErrBotArchived
	}

	msgs, err := e.deps.Store.ListMessagesAfterSeq(ctx, bot.ID, 0)
	if err != nil {
		return model.Message{}, err
	}
	var prompt *model.SecretPrompt
	for i := range msgs {
		if msgs[i].EventType != model.EventSecretPrompt {
			continue
		}
		var p model.SecretPrompt
		if err := json.Unmarshal([]byte(msgs[i].Content), &p); err != nil {
			continue
		}
		if p.ID == req.SecretID {
			prompt = &p
			break
		}
	}
	if prompt == nil {
		return model.Message{}, fmt.Errorf("secret request %q %w", req.SecretID, model.ErrNotFound)
	}
	for i := range msgs {
		if msgs[i].EventType == model.EventSecretResponse && extractSecretID(msgs[i].Content) == req.SecretID {
			return model.Message{}, fmt.Errorf("secret request has already been completed")
		}
	}

	if req.Cancelled {
		content := fmt.Sprintf("User declined secret request %q for `%s`.", prompt.Name, prompt.Path)
		return e.deliverSecretResponse(ctx, pod, bot, sender, prompt, content, true)
	}

	if req.Value == "" {
		return model.Message{}, fmt.Errorf("secret value must not be empty")
	}

	acc := e.secretAccessor()
	if acc == nil {
		return model.Message{}, fmt.Errorf("secret input is unavailable in this sandbox")
	}

	info, err := acc.InspectSecretTarget(ctx, pod, prompt.Path)
	if err != nil {
		return model.Message{}, err
	}
	if info.IsDir {
		return model.Message{}, fmt.Errorf("path %s is an existing directory", prompt.Path)
	}
	if info.Exists && !info.IsRegular {
		return model.Message{}, fmt.Errorf("path %s is not a regular file", prompt.Path)
	}
	if !info.Writable {
		return model.Message{}, fmt.Errorf("path %s is not writable by sandbox user", prompt.Path)
	}

	switch prompt.Kind {
	case "file":
		if info.Exists && !prompt.Overwrite {
			return model.Message{}, fmt.Errorf("file %s already exists; pass overwrite=true to replace it", prompt.Path)
		}
		data := []byte(req.Value)
		if prompt.TrailingNewline && (len(data) == 0 || data[len(data)-1] != '\n') {
			data = append(data, '\n')
		}
		writtenLen := len(data)
		if err := acc.WriteSecretBytes(ctx, pod, prompt.Path, data); err != nil {
			for i := range data {
				data[i] = 0
			}
			return model.Message{}, err
		}
		for i := range data {
			data[i] = 0
		}
		e.publishWorkspaceChanged(pod, bot.ID, []string{prompt.Path}, "secret_write")
		content := fmt.Sprintf("Secret %q saved to `%s` (%d bytes, mode 0600). Do not read or print the raw secret value; invoke commands that consume `%s` directly.", prompt.Name, prompt.Path, writtenLen, prompt.Path)
		return e.deliverSecretResponse(ctx, pod, bot, sender, prompt, content, false)

	case "env":
		var merged []byte
		if info.Exists {
			existing, rerr := e.deps.Sandbox.ReadFileBytes(ctx, pod, prompt.Path, (1<<20)+1)
			if rerr != nil {
				return model.Message{}, rerr
			}
			definedVars, verr := validateAndInspectDotenv(prompt.Path, existing)
			if verr != nil {
				for i := range existing {
					existing[i] = 0
				}
				return model.Message{}, verr
			}
			if definedVars[prompt.VarName] && !prompt.Overwrite {
				for i := range existing {
					existing[i] = 0
				}
				return model.Message{}, fmt.Errorf("variable %s is already defined in %s; pass overwrite=true to update it", prompt.VarName, prompt.Path)
			}
			merged, verr = upsertDotenvVar(existing, prompt.VarName, req.Value)
			for i := range existing {
				existing[i] = 0
			}
			if verr != nil {
				return model.Message{}, verr
			}
		} else {
			merged = []byte(formatDotenvAssignment(prompt.VarName, req.Value) + "\n")
		}
		if err := acc.WriteSecretBytes(ctx, pod, prompt.Path, merged); err != nil {
			for i := range merged {
				merged[i] = 0
			}
			return model.Message{}, err
		}
		valueLen := utf8.RuneCountInString(req.Value)
		for i := range merged {
			merged[i] = 0
		}
		e.publishWorkspaceChanged(pod, bot.ID, []string{prompt.Path}, "secret_write")
		content := fmt.Sprintf("Secret variable `%s` (%s) saved in `%s` (value length: %d chars, mode 0600). Do not read or print the raw secret value; load or pass `%s` directly to commands.", prompt.VarName, prompt.Name, prompt.Path, valueLen, prompt.Path)
		return e.deliverSecretResponse(ctx, pod, bot, sender, prompt, content, false)

	default:
		return model.Message{}, fmt.Errorf("unknown secret kind %q", prompt.Kind)
	}
}

func (e *Engine) deliverSecretResponse(ctx context.Context, pod model.Pod, bot model.Bot, sender string, prompt *model.SecretPrompt, content string, cancelled bool) (model.Message, error) {
	hopCount := 0
	chainID := newChainID()
	originNonHuman := false
	var originRequester *model.BashApprovalRequester
	if prompt != nil {
		originNonHuman = prompt.OriginNonHuman
		if cancelled || originNonHuman {
			hopCount = prompt.OriginHop
			if strings.TrimSpace(prompt.OriginChainID) != "" {
				chainID = prompt.OriginChainID
			}
			originRequester = prompt.OriginRequester
		}
	}
	secretID := ""
	if prompt != nil {
		secretID = prompt.ID
	}
	msg, _, err := e.deliver(ctx, pod, bot, deliverSpec{
		eventType:        model.EventSecretResponse,
		content:          content,
		sender:           sender,
		secretID:         secretID,
		hopCount:         hopCount,
		chainID:          chainID,
		nonHumanResponse: cancelled,
		originNonHuman:   originNonHuman,
		originRequester:  originRequester,
	})
	return msg, err
}

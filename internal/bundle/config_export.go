package bundle

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"text/template/parse"

	"github.com/BurntSushi/toml"
)

// ConfigCredentialMarker replaces every non-empty credential value in a config
// file exported into a support bundle. An empty value stays empty, so a bundle
// still shows whether a credential is configured.
const ConfigCredentialMarker = "<set>"

// ScrubConfigTOML re-encodes an ntm TOML config file (the global config, the
// effective config, or a project .ntm/config.toml overlay) for a support
// bundle with its credentials removed by key rather than by pattern, so it
// holds whatever the redaction mode and the operator's [redaction] rules are:
//
//   - encryption.keyring and encryption.key_command are dropped.
//   - Values of credential-named keys become ConfigCredentialMarker; the key
//     names stay. That is agent_mail.token and any key whose name ends like
//     a token, secret, password, key (api_key, hmac_key, openai_key; but not
//     agent_mail_project_key, a project path), credential, authorization,
//     bearer, jwt, cookie or header, singular or plural (a number under a
//     plural name, such as max_tokens, is a count and stays), any auth*
//     key, and every value of an env table (command_hooks[].env).
//   - Strings under a webhook table or key (notifications.webhook.url) that
//     hold an address carry their secret in the path and become
//     ConfigCredentialMarker.
//   - Any other URL keeps its scheme and host, with userinfo, query values
//     and fragment replaced by ConfigCredentialMarker, and its path kept
//     only when it is plain words (agent_mail.url's /mcp/); a path that
//     could hold a secret (a Telegram bot token, a Discord webhook token)
//     becomes ConfigCredentialMarker.
//   - A value that does not parse as a URL with a scheme and host fails
//     closed: under a URL-named key (url, uri, endpoint, address), or when
//     it holds "://" or a user:password@ form, it becomes
//     ConfigCredentialMarker whole.
//   - A webhook payload template (notifications.webhook.template) stays
//     readable only when its literal text and constants are plain words; a
//     payload can carry a service's token in its text (a Pushover body), so
//     any other template becomes ConfigCredentialMarker with its length and
//     the fields it uses (scrubConfigTemplate).
//   - A table key name that may itself be a credential (a token used as a
//     table name, a webhook URL as a key) becomes ConfigCredentialMarker,
//     numbered <set-2>, <set-3>... when a table holds several; under a
//     credential table (headers, env, secrets) any name that is not plain
//     words does. Header and variable names such as Authorization and
//     DEPLOY_KEY, and model names such as claude-3-5-sonnet-20241022, stay
//     (configNameMayHoldCredential).
//
// Everything else is kept readable. Callers still run regex redaction over
// the result for secrets embedded in free-form values such as commands.
func ScrubConfigTOML(data []byte) ([]byte, error) {
	var values map[string]any
	if _, err := toml.Decode(string(data), &values); err != nil {
		// A parse error can quote the offending text; report only where.
		var parseErr toml.ParseError
		if errors.As(err, &parseErr) {
			return nil, fmt.Errorf("config is not valid TOML (line %d)", parseErr.Position.Line)
		}
		return nil, errors.New("config is not valid TOML")
	}
	if enc, ok := values["encryption"].(map[string]any); ok {
		delete(enc, "keyring")
		delete(enc, "key_command")
	}
	scrubConfigTable(values, false)
	var out bytes.Buffer
	if err := toml.NewEncoder(&out).Encode(values); err != nil {
		return nil, fmt.Errorf("encode scrubbed config: %w", err)
	}
	return out.Bytes(), nil
}

// credentialConfigKeySuffixes match normalized key names (lowercase, letters
// and digits only) whose values are credentials. The plural of each (the
// suffix plus "s": tokens, api_keys, secrets, extra_headers) matches too.
var credentialConfigKeySuffixes = []string{
	"token", "secret", "password", "passwd", "passphrase", "key",
	"credential", "authorization", "bearer", "jwt", "cookie", "header",
	"keycommand", "dsn",
}

// nonCredentialConfigKeySuffixes end like a credential key but name
// something else: an Agent Mail project key is the project's path.
var nonCredentialConfigKeySuffixes = []string{"projectkey", "projectkeys"}

// credentialConfigTables are tables whose every value is a credential.
var credentialConfigTables = map[string]bool{
	"env": true, "environment": true, "envvars": true, "keyring": true,
}

// urlConfigKeySuffixes match normalized key names whose values are
// addresses: a value under one that is not a full URL is masked whole.
var urlConfigKeySuffixes = []string{"url", "uri", "endpoint"}

func normalizeConfigKey(key string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(key) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// hasConfigKeySuffix reports whether name ends with one of suffixes or its
// plural.
func hasConfigKeySuffix(name string, suffixes []string) bool {
	for _, suffix := range suffixes {
		if strings.HasSuffix(name, suffix) || strings.HasSuffix(name, suffix+"s") {
			return true
		}
	}
	return false
}

func isCredentialConfigKey(name string) bool {
	if credentialConfigTables[name] || strings.HasPrefix(name, "auth") {
		return true
	}
	return hasConfigKeySuffix(name, credentialConfigKeySuffixes) &&
		!hasConfigKeySuffix(name, nonCredentialConfigKeySuffixes)
}

// isConfigCount reports whether value, under the credential-named key name,
// is a count rather than a credential: a number under a plural name
// (max_tokens = 8000).
func isConfigCount(name string, value any) bool {
	if !strings.HasSuffix(name, "s") {
		return false
	}
	switch value.(type) {
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return true
	}
	return false
}

func scrubConfigTable(table map[string]any, inWebhook bool) {
	var secretKeys []string
	for key, value := range table {
		name := normalizeConfigKey(key)
		switch {
		case isCredentialConfigKey(name) && !isConfigCount(name, value):
			table[key] = maskConfigValue(value)
		case strings.Contains(name, "webhook"):
			if s, ok := value.(string); ok {
				table[key] = maskConfigValue(s)
			} else {
				table[key] = scrubConfigValue(value, true)
			}
		case inWebhook && strings.HasSuffix(name, "template"):
			table[key] = scrubConfigTemplate(value)
		case hasConfigKeySuffix(name, urlConfigKeySuffixes):
			table[key] = scrubConfigAddress(value, inWebhook)
		default:
			table[key] = scrubConfigValue(value, inWebhook)
		}
		if configNameMayHoldCredential(key, inWebhook, false) {
			secretKeys = append(secretKeys, key)
		}
	}
	maskConfigKeys(table, secretKeys)
}

// configNameMayHoldCredential reports whether s, a table key name or text in
// a webhook template, may carry a credential: the URL rules would change it
// (a URL with a secret, a user:password@ form; with strict, any URL), or a
// run of its letters and digits does not read as a word (plainConfigWord).
// With strict, every run must be a word of at most 24 characters, the limit
// for a plain URL path segment. Without it, only a run of 16 or more counts,
// so model names (claude-3-5-sonnet-20241022, qwen2.5-coder:32b) and labels
// stay while a token used as a name (a GitHub token, a Pushover key) does
// not.
func configNameMayHoldCredential(s string, inWebhook, strict bool) bool {
	if scrubConfigURL(s, inWebhook || strict) != s {
		return true
	}
	for _, run := range configWordRuns(s) {
		if plainConfigWord(run) && (!strict || len(run) <= 24) {
			continue
		}
		if strict || len(run) >= 16 {
			return true
		}
	}
	return false
}

// configWordRuns splits s into its runs of ASCII letters and digits.
func configWordRuns(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	})
}

// plainConfigWord reports whether run, letters and digits only, reads as a
// word rather than a random token: its letters keep one case pattern (lower,
// UPPER or Capitalized) and at most three digits follow them (S3, HTTP2,
// SHA256, v1), or it is a number of at most four digits. A token mixes case
// or interleaves digits (azGDORePK8gMaC0, 16C7e42F292c).
func plainConfigWord(run string) bool {
	letters := strings.TrimRight(run, "0123456789")
	digits := len(run) - len(letters)
	if letters == "" {
		return digits <= 4
	}
	if digits > 3 || strings.ContainsAny(letters, "0123456789") {
		return false
	}
	lower := strings.ToLower(letters)
	return letters == lower || letters == strings.ToUpper(letters) || letters[1:] == lower[1:]
}

// maskConfigKeys renames each of keys in table to ConfigCredentialMarker,
// numbered (<set-2>, <set-3>) when a table holds several, keeping its value.
func maskConfigKeys(table map[string]any, keys []string) {
	sort.Strings(keys)
	n := 0
	for _, key := range keys {
		value := table[key]
		delete(table, key)
		masked := ConfigCredentialMarker
		for {
			n++
			if n > 1 {
				masked = fmt.Sprintf("<set-%d>", n)
			}
			if _, taken := table[masked]; !taken {
				break
			}
		}
		table[masked] = value
	}
}

// scrubConfigTemplate keeps a webhook payload template readable when it
// parses as a Go template and its literal text, comments and constants hold
// only plain words (plainConfigTemplateText). Any other template may carry a
// credential in its text (a Pushover body holds the application token and
// user key) and becomes ConfigCredentialMarker with its length and the
// fields it uses, so a bundle still shows what the payload draws on.
func scrubConfigTemplate(value any) any {
	s, ok := value.(string)
	if !ok {
		return maskConfigValue(value)
	}
	if s == "" {
		return s
	}
	scan := configTemplateScan{fields: map[string]bool{}}
	tree := parse.New("webhook")
	tree.Mode = parse.ParseComments | parse.SkipFuncCheck
	trees := map[string]*parse.Tree{}
	if _, err := tree.Parse(s, "", "", trees); err != nil {
		return fmt.Sprintf("%s (%d-byte template that does not parse)", ConfigCredentialMarker, len(s))
	}
	scan.node(tree.Root)
	for _, defined := range trees {
		scan.node(defined.Root)
	}
	if !scan.secret {
		return s
	}
	summary := fmt.Sprintf("%s (%d-byte template", ConfigCredentialMarker, len(s))
	if len(scan.fields) > 0 {
		fields := make([]string, 0, len(scan.fields))
		for field := range scan.fields {
			fields = append(fields, field)
		}
		sort.Strings(fields)
		summary += "; fields " + strings.Join(fields, " ")
	}
	return summary + ")"
}

// plainConfigTemplateText reports whether text, literal text or a constant
// in a webhook template, holds only plain words: configNameMayHoldCredential
// finds nothing in it in strict mode, and no word is credential-named (the
// "token" of {"token":"..."}).
func plainConfigTemplateText(text string) bool {
	if configNameMayHoldCredential(text, true, true) {
		return false
	}
	for _, run := range configWordRuns(text) {
		if isCredentialConfigKey(strings.ToLower(run)) {
			return false
		}
	}
	return true
}

// configTemplateScan walks a parsed webhook template. Every piece of the
// template a writer chooses is a node here (text, comments, string and number
// constants, identifiers, template names); the rest is template grammar.
type configTemplateScan struct {
	secret bool
	fields map[string]bool
}

func (s *configTemplateScan) text(text string) {
	if !plainConfigTemplateText(text) {
		s.secret = true
	}
}

// idents checks names a template refers to (fields, variables, functions),
// which a writer could also fill with a token.
func (s *configTemplateScan) idents(idents ...string) bool {
	for _, ident := range idents {
		if configNameMayHoldCredential(ident, false, false) {
			s.secret = true
			return false
		}
	}
	return true
}

func (s *configTemplateScan) node(node parse.Node) {
	switch n := node.(type) {
	case *parse.ListNode:
		if n != nil {
			for _, child := range n.Nodes {
				s.node(child)
			}
		}
	case *parse.TextNode:
		s.text(string(n.Text))
	case *parse.CommentNode:
		s.text(n.Text)
	case *parse.StringNode:
		s.text(n.Text)
	case *parse.NumberNode:
		s.text(n.Text)
	case *parse.ActionNode:
		s.node(n.Pipe)
	case *parse.PipeNode:
		if n != nil {
			for _, decl := range n.Decl {
				s.node(decl)
			}
			for _, cmd := range n.Cmds {
				s.node(cmd)
			}
		}
	case *parse.CommandNode:
		for _, arg := range n.Args {
			s.node(arg)
		}
	case *parse.FieldNode:
		if s.idents(n.Ident...) {
			s.fields["."+strings.Join(n.Ident, ".")] = true
		}
	case *parse.VariableNode:
		s.idents(n.Ident...)
	case *parse.IdentifierNode:
		s.idents(n.Ident)
	case *parse.ChainNode:
		s.idents(n.Field...)
		s.node(n.Node)
	case *parse.IfNode:
		s.branch(&n.BranchNode)
	case *parse.RangeNode:
		s.branch(&n.BranchNode)
	case *parse.WithNode:
		s.branch(&n.BranchNode)
	case *parse.TemplateNode:
		s.text(n.Name)
		s.node(n.Pipe)
	case *parse.DotNode, *parse.NilNode, *parse.BoolNode, *parse.BreakNode, *parse.ContinueNode:
	default:
		// A node this walk does not know may hold anything.
		s.secret = true
	}
}

func (s *configTemplateScan) branch(n *parse.BranchNode) {
	s.node(n.Pipe)
	s.node(n.List)
	s.node(n.ElseList)
}

// scrubConfigAddress scrubs the value of a URL-named key: a string, or a list
// of them, that is not a full URL is masked whole.
func scrubConfigAddress(value any, inWebhook bool) any {
	switch v := value.(type) {
	case string:
		if _, ok := parseFullConfigURL(v); !ok {
			return maskConfigValue(v)
		}
		return scrubConfigURL(v, inWebhook)
	case []any:
		for i, elem := range v {
			v[i] = scrubConfigAddress(elem, inWebhook)
		}
		return v
	}
	return scrubConfigValue(value, inWebhook)
}

func scrubConfigValue(value any, inWebhook bool) any {
	switch v := value.(type) {
	case map[string]any:
		scrubConfigTable(v, inWebhook)
	case []map[string]any:
		for _, table := range v {
			scrubConfigTable(table, inWebhook)
		}
	case []any:
		for i, elem := range v {
			v[i] = scrubConfigValue(elem, inWebhook)
		}
	case string:
		return scrubConfigURL(v, inWebhook)
	}
	return value
}

// maskConfigValue replaces every leaf under a credential key, keeping
// booleans (which only say whether something is on) and the table keys that
// read as plain names (Authorization, DEPLOY_KEY); any other key under a
// credential table may be the credential itself and is masked too.
func maskConfigValue(value any) any {
	switch v := value.(type) {
	case string:
		if v == "" {
			return v
		}
	case bool:
		return v
	case map[string]any:
		var secretKeys []string
		for key, elem := range v {
			v[key] = maskConfigValue(elem)
			if configNameMayHoldCredential(key, true, true) {
				secretKeys = append(secretKeys, key)
			}
		}
		maskConfigKeys(v, secretKeys)
		return v
	case []map[string]any:
		for _, table := range v {
			maskConfigValue(table)
		}
		return v
	case []any:
		for i, elem := range v {
			v[i] = maskConfigValue(elem)
		}
		return v
	}
	return ConfigCredentialMarker
}

// parseFullConfigURL parses s as a URL with a scheme and a host.
func parseFullConfigURL(s string) (*url.URL, bool) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, false
	}
	return u, true
}

// mayHoldConfigCredential reports whether s, which is not a full URL, may
// still carry a credential: it holds "://" (a URL net/url rejected, such as
// a password with a character URLs do not allow, or one after a leading
// space), or a user:password@ form. An address such as ops@example.test or
// git@host:repo has no colon before its "@" and stays readable.
func mayHoldConfigCredential(s string) bool {
	if strings.Contains(s, "://") {
		return true
	}
	at := strings.LastIndex(s, "@")
	return at > 0 && strings.Contains(s[:at], ":")
}

// plainConfigURLPath reports whether every segment of an escaped URL path is
// a plain lowercase word (letters, '.', '-', '_') or a version tag such as
// v1, and so cannot hold a token. Anything else may be a secret: Telegram
// puts its bot token in the path, Discord and Slack their webhook tokens.
func plainConfigURLPath(path string) bool {
	for _, segment := range strings.Split(strings.Trim(path, "/"), "/") {
		if segment == "" {
			continue
		}
		if len(segment) > 24 {
			return false
		}
		version := len(segment) > 1 && segment[0] == 'v'
		for i, r := range segment {
			switch {
			case r >= 'a' && r <= 'z':
				version = version && i == 0
			case r >= '0' && r <= '9':
				if !version {
					return false
				}
			case r == '.' || r == '-' || r == '_':
				version = false
				if i == 0 {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

func scrubConfigURL(s string, inWebhook bool) string {
	u, ok := parseFullConfigURL(s)
	if !ok {
		if mayHoldConfigCredential(s) {
			return ConfigCredentialMarker
		}
		return s
	}
	if inWebhook {
		return ConfigCredentialMarker
	}
	path := u.EscapedPath()
	plainPath := plainConfigURLPath(path)
	if u.User == nil && u.RawQuery == "" && u.Fragment == "" && plainPath {
		return s
	}
	var b strings.Builder
	b.WriteString(u.Scheme + "://")
	if u.User != nil {
		b.WriteString(ConfigCredentialMarker + "@")
	}
	b.WriteString(u.Host)
	if plainPath {
		b.WriteString(path)
	} else {
		b.WriteString("/" + ConfigCredentialMarker)
	}
	if u.RawQuery != "" {
		// Parameter names stay when each is a plain word; a bare token
		// (?Zq3xY9) parses as a name and masks the whole query.
		params := []string{ConfigCredentialMarker}
		if query := u.Query(); len(query) > 0 {
			params = params[:0]
			for name := range query {
				if !plainConfigURLPath(name) {
					params = []string{ConfigCredentialMarker}
					break
				}
				params = append(params, name+"="+ConfigCredentialMarker)
			}
			sort.Strings(params)
		}
		b.WriteString("?" + strings.Join(params, "&"))
	}
	if u.Fragment != "" {
		b.WriteString("#" + ConfigCredentialMarker)
	}
	return b.String()
}

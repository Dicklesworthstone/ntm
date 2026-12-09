package bundle

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"text/template/parse"
	"unicode"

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
//     key, and every value of an env table (command_hooks[].env). A field
//     the config structs define as something else keeps its value
//     (nonCredentialConfigFields: a [[palette]] entry's key is its
//     keybinding).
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
//     readable only when its literal text and constants are plain words
//     (lower, UPPER, Capitalized or camelCase such as GitHub, numbers of up
//     to 8 digits, #rrggbb colours, @mentions) and give no credential-named
//     label (token, api_key, topic) a value; a payload can carry a
//     service's token in its text (a Pushover body), so any other template
//     becomes ConfigCredentialMarker with its length and the fields it uses
//     (scrubConfigTemplate).
//   - A table key name that may itself be a credential (a token used as a
//     table name, a UUID, a webhook URL as a key) becomes
//     ConfigCredentialMarker, numbered <set-2>, <set-3>... when a table holds
//     several; under a credential table (headers, env, secrets) any name
//     that is not plain words does. Header and variable names such as
//     Authorization, X-GitHub-Event and DEPLOY_KEY, model names such as
//     claude-3-5-sonnet-20241022, and camelCase names stay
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
	scrubConfigTable(values, "", false)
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

// nonCredentialConfigFields are config fields, by table path (an array of
// tables adds no index), whose names end like a credential key's but that
// the config structs define as something else: a [[palette]] entry's key is
// the keybinding that runs its command (config.PaletteCmd.Key). A bare key
// anywhere else is still read as a credential.
var nonCredentialConfigFields = map[string]bool{"palette.key": true}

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

// scrubConfigTable scrubs table, found at path (its table keys joined by
// dots, "" for the document).
func scrubConfigTable(table map[string]any, path string, inWebhook bool) {
	var secretKeys []string
	for key, value := range table {
		name := normalizeConfigKey(key)
		field := key
		if path != "" {
			field = path + "." + key
		}
		switch {
		case nonCredentialConfigFields[field]:
			table[key] = scrubConfigValue(value, field, inWebhook)
		case isCredentialConfigKey(name) && !isConfigCount(name, value):
			table[key] = maskConfigValue(value)
		case strings.Contains(name, "webhook"):
			if s, ok := value.(string); ok {
				table[key] = maskConfigValue(s)
			} else {
				table[key] = scrubConfigValue(value, field, true)
			}
		case inWebhook && strings.HasSuffix(name, "template"):
			table[key] = scrubConfigTemplate(value)
		case hasConfigKeySuffix(name, urlConfigKeySuffixes):
			table[key] = scrubConfigAddress(value, field, inWebhook)
		default:
			table[key] = scrubConfigValue(value, field, inWebhook)
		}
		if configNameMayHoldCredential(key, inWebhook, configKeyName) {
			secretKeys = append(secretKeys, key)
		}
	}
	maskConfigKeys(table, secretKeys)
}

// configTextKind is where a string the credential rules judge appears.
type configTextKind int

const (
	// configKeyName is the key of an ordinary table (a model name, an
	// alias, a route) or a name a webhook template refers to.
	configKeyName configTextKind = iota
	// configCredentialName is the key of a credential table (headers, env,
	// secrets): a header or variable name.
	configCredentialName
	// configPayloadText is literal text in a webhook payload template.
	configPayloadText
)

// configTokenLength is how many characters of runs that do not read as
// words (configWordShape) make a key name a possible credential, counted
// over the whole name: a token split by dashes or underscores
// (xoxb-...-abcdEFGH-ijklMNOP-...) has as much entropy as one unbroken run.
const configTokenLength = 16

// configNameMayHoldCredential reports whether s, a key name or text in a
// webhook template (kind says which), may carry a credential:
//
//   - the URL rules would change it: a URL with a secret, a user:password@
//     form; for anything but an ordinary key name, any URL;
//   - it holds a UUID (8-4-4-4-12 hex digits), a common key shape;
//   - one of its tokens (text between spaces, quotes and JSON punctuation)
//     runs more than one camelCase word together (two in an ordinary key
//     name): a real name has one (X-GitHub-Event), a random token split by
//     dashes reads as several;
//   - an ordinary key name: its runs of letters and digits that do not read
//     as words (configWordShape) add up to configTokenLength characters or
//     more, a camelCase run counting half, so model names
//     (claude-3-5-sonnet-20241022, qwen2.5-coder:32b), camelCase names and
//     labels stay while a token used as a name (a GitHub token, a Pushover
//     key, a dash-split Slack token) does not;
//   - a credential table's key or payload text: any run does not read as a
//     word, or is longer than a word is: 24 characters for a header or
//     variable name (PYTHONDONTWRITEBYTECODE), 15 in payload text, where a
//     long lowercase run is as likely a topic or token as a word. In payload
//     text a #rrggbb colour is not a run.
func configNameMayHoldCredential(s string, inWebhook bool, kind configTextKind) bool {
	if scrubConfigURL(s, inWebhook || kind != configKeyName) != s {
		return true
	}
	if configHoldsUUID(s) {
		return true
	}
	// A name or a word of prose runs at most one camelCase word into its
	// dashes and dots (X-GitHub-Event); a random token split by dashes
	// (XOPKH-TehmJ-yRsn0-OEYFz) reads as several.
	maxCompounds := 1
	if kind == configKeyName {
		maxCompounds = 2
	}
	for _, chunk := range strings.FieldsFunc(s, isConfigChunkBreak) {
		compounds := 0
		for _, run := range configWordRuns(chunk) {
			if configWordShape(run) == configCompoundWord {
				compounds++
			}
		}
		if compounds > maxCompounds {
			return true
		}
	}
	if kind == configKeyName {
		// Twice the characters of runs that are not words, plus those of
		// camelCase runs, which a random run matches by chance more often
		// than a plain word.
		weight := 0
		for _, run := range configWordRuns(s) {
			switch configWordShape(run) {
			case configNotAWord:
				weight += 2 * len(run)
			case configCompoundWord:
				weight += len(run)
			}
		}
		return weight >= 2*configTokenLength
	}
	longestWord := 24
	if kind == configPayloadText {
		longestWord = 15
		s = withoutConfigColours(s)
	}
	for _, run := range configWordRuns(s) {
		if !plainConfigWord(run) || len(run) > longestWord {
			return true
		}
	}
	return false
}

// configWordRuns splits s into its runs of ASCII letters and digits.
func configWordRuns(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return !isConfigWordByte(r) })
}

func isConfigWordByte[T byte | rune](c T) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// isConfigChunkBreak reports whether r separates the tokens of a text:
// space, a quote, or JSON punctuation other than ':'. A token keeps its
// dashes, dots, slashes, colons and base64 characters.
func isConfigChunkBreak(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune("\"'`,;{}[]()<>", r)
}

func isConfigHexByte[T byte | rune](c T) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// configHoldsUUID reports whether s holds a UUID: hex groups of 8, 4, 4, 4
// and 12 digits joined by dashes.
func configHoldsUUID(s string) bool {
	pieces := strings.FieldsFunc(s, func(r rune) bool { return r != '-' && !isConfigHexByte(r) })
	for _, piece := range pieces {
		groups := strings.Split(piece, "-")
		for i := 0; i+5 <= len(groups); i++ {
			if len(groups[i]) == 8 && len(groups[i+1]) == 4 && len(groups[i+2]) == 4 &&
				len(groups[i+3]) == 4 && len(groups[i+4]) == 12 {
				return true
			}
		}
	}
	return false
}

// withoutConfigColours blanks the CSS colours (#36a64f, #fff) in s: a Slack
// attachment's colour is not a credential.
func withoutConfigColours(s string) string {
	b := []byte(s)
	for i := 0; i < len(b); i++ {
		if b[i] != '#' {
			continue
		}
		j := i + 1
		for j < len(b) && isConfigHexByte(b[j]) {
			j++
		}
		if n := j - i - 1; (n == 3 || n == 4 || n == 6 || n == 8) && (j == len(b) || !isConfigWordByte(b[j])) {
			for k := i; k < j; k++ {
				b[k] = ' '
			}
		}
		i = j - 1
	}
	return string(b)
}

// plainConfigWord reports whether run, letters and digits only, reads as a
// word rather than a random token (configWordShape).
func plainConfigWord(run string) bool {
	return configWordShape(run) != configNotAWord
}

// configWordKind is how a run of letters and digits reads (configWordShape).
type configWordKind int

const (
	// configNotAWord is a random-looking run: digits inside letters
	// (azGDORePK8gMaC0, 16C7e42F292c), case mixed at random
	// (xKqPzLmNwRtYvBcDfGhJ, abcdEFGH), or a number of more than 8 digits.
	configNotAWord configWordKind = iota
	// configSimpleWord keeps one case pattern (lower, UPPER, Capitalized)
	// with at most three digits after it (S3, HTTP2, SHA256, v1), or is a
	// number of at most 8 digits (a count, a date such as 20241022, a colour
	// such as 15158332).
	configSimpleWord
	// configCompoundWord runs words together in camelCase or PascalCase
	// (configCompoundLetters), with at most three digits after them
	// (MarkdownV2).
	configCompoundWord
)

// configWordShape classes run, letters and digits only.
func configWordShape(run string) configWordKind {
	letters := strings.TrimRight(run, "0123456789")
	digits := len(run) - len(letters)
	if letters == "" {
		if digits <= 8 {
			return configSimpleWord
		}
		return configNotAWord
	}
	if digits > 3 || strings.ContainsAny(letters, "0123456789") {
		return configNotAWord
	}
	lower := strings.ToLower(letters)
	if letters == lower || letters == strings.ToUpper(letters) || letters[1:] == lower[1:] {
		return configSimpleWord
	}
	if configCompoundLetters(letters) {
		return configCompoundWord
	}
	return configNotAWord
}

// configCompoundLetters reports whether letters, mixed case, read as at most
// four words run together: an optional lowercase word, then Capitalized
// words and acronyms (at most four capitals before a word, three at the
// end), with at most one of them short (a lowercase or Capitalized word of
// one or two letters, a one-capital acronym): GitHub, OpenAI, iOS, macOS,
// eBay, MySQL, OAuth, LinkedIn, ChatGPT, JSONPath, XMLHttpRequest,
// dangerouslySkipPermissions. A random run changes case more often and in
// shorter steps (xKqPzLmNwRtYvBcDfGhJ, wAVzAw, azPyI) or ends in a long
// capital run (abcdEFGH).
func configCompoundLetters(letters string) bool {
	isUpper := func(c byte) bool { return c >= 'A' && c <= 'Z' }
	words, short := 0, 0
	for i := 0; i < len(letters); words++ {
		start := i
		if !isUpper(letters[i]) {
			// Only the first word starts lowercase; every later one
			// starts at a capital and takes the lowercase after it.
			if i > 0 {
				return false
			}
			for i < len(letters) && !isUpper(letters[i]) {
				i++
			}
			if i-start < 3 {
				short++
			}
			continue
		}
		j := i
		for j < len(letters) && isUpper(letters[j]) {
			j++
		}
		switch {
		case j-i == 1 && j < len(letters):
			// A Capitalized word.
			for j < len(letters) && !isUpper(letters[j]) {
				j++
			}
			if j-start < 3 {
				short++
			}
			i = j
		case j == len(letters):
			// An acronym that ends the run (OpenAI, iOS).
			if j-i > 3 {
				return false
			}
			if j-i == 1 {
				short++
			}
			i = j
		default:
			// Capitals before a lowercase letter: an acronym whose last
			// capital starts the next word (XMLHttp, OAuth).
			if j-1-i > 4 {
				return false
			}
			if j-1-i == 1 {
				short++
			}
			i = j - 1
		}
	}
	return words <= 4 && short <= 1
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
// in a webhook template, holds only plain words (configNameMayHoldCredential
// finds nothing in it as payload text) and gives no credential-named label a
// value of its own (configCredentialLabel: the "token" of {"token":"abc"}).
// openLabel reports that text ends where such a label's value begins, so
// the template's next piece is that value.
func plainConfigTemplateText(text string) (plain, openLabel bool) {
	if configNameMayHoldCredential(text, true, configPayloadText) {
		return false, false
	}
	literal, open := configCredentialLabel(text)
	return !literal, open
}

// configCredentialLabel finds the credential-named words in text
// (isCredentialConfigKey, or an ntfy "topic", which is the topic's only
// secret) used as labels: followed, past a closing quote, by ':' or '=', or
// for "Bearer" by a space. literal reports a label whose value text itself
// carries: a scalar, not an empty string, an object or a list, and not a
// count under a plural name (tokens: 1200). open reports that text ends with
// a label, so its value is whatever comes next. A credential word in prose
// ("rotate the API key") labels nothing.
func configCredentialLabel(text string) (literal, open bool) {
	for i := 0; i < len(text); {
		if !isConfigWordByte(text[i]) {
			i++
			continue
		}
		j := i
		for j < len(text) && isConfigWordByte(text[j]) {
			j++
		}
		word := strings.ToLower(text[i:j])
		i = j
		if !isCredentialConfigKey(word) && word != "topic" {
			continue
		}
		if word == "bearer" {
			// An HTTP auth scheme: its credential follows after a space.
			if after := strings.TrimLeft(text[j:], " \t"); after != text[j:] && after != "" && isConfigWordByte(after[0]) {
				return true, false
			}
		}
		rest := strings.TrimLeft(text[j:], "\"'` \t")
		if rest == "" || (rest[0] != ':' && rest[0] != '=') {
			continue
		}
		value := strings.TrimLeft(rest[1:], " \t")
		if value != "" && strings.ContainsRune("\"'`", rune(value[0])) {
			value = value[1:]
		}
		switch {
		case value == "":
			open = true
		case strings.ContainsRune("\"'`{[,}]", rune(value[0])):
			// An empty string, an object or a list: no value here.
		case strings.HasSuffix(word, "s") && value[0] >= '0' && value[0] <= '9':
			// A count under a plural name.
		default:
			return true, false
		}
	}
	return false, open
}

// configTemplateScan walks a parsed webhook template. Every piece of the
// template a writer chooses is a node here (text, comments, string and number
// constants, identifiers, template names); the rest is template grammar.
type configTemplateScan struct {
	secret bool
	fields map[string]bool
	// openLabel is set while the last literal text ended with a
	// credential-named label, so a constant that follows is its value.
	openLabel bool
}

func (s *configTemplateScan) text(text string) {
	plain, open := plainConfigTemplateText(text)
	if !plain {
		s.secret = true
	}
	s.openLabel = open
}

// constant checks a constant the template writes ({{"..."}}, a number, a
// template name): plain words, and not the value of a credential label the
// text before it opened.
func (s *configTemplateScan) constant(text string) {
	if plain, _ := plainConfigTemplateText(text); !plain || s.openLabel {
		s.secret = true
	}
}

// idents checks names a template refers to (fields, variables, functions),
// which a writer could also fill with a token.
func (s *configTemplateScan) idents(idents ...string) bool {
	for _, ident := range idents {
		if configNameMayHoldCredential(ident, false, configKeyName) {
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
		s.constant(n.Text)
	case *parse.NumberNode:
		s.constant(n.Text)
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
		s.constant(n.Name)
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
func scrubConfigAddress(value any, path string, inWebhook bool) any {
	switch v := value.(type) {
	case string:
		if _, ok := parseFullConfigURL(v); !ok {
			return maskConfigValue(v)
		}
		return scrubConfigURL(v, inWebhook)
	case []any:
		for i, elem := range v {
			v[i] = scrubConfigAddress(elem, path, inWebhook)
		}
		return v
	}
	return scrubConfigValue(value, path, inWebhook)
}

// scrubConfigValue scrubs value, found at path (see scrubConfigTable).
func scrubConfigValue(value any, path string, inWebhook bool) any {
	switch v := value.(type) {
	case map[string]any:
		scrubConfigTable(v, path, inWebhook)
	case []map[string]any:
		for _, table := range v {
			scrubConfigTable(table, path, inWebhook)
		}
	case []any:
		for i, elem := range v {
			v[i] = scrubConfigValue(elem, path, inWebhook)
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
			if configNameMayHoldCredential(key, true, configCredentialName) {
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
// space), or a user:password@ form: an "@" right after a character that is
// not a space or a quote, with a colon before it since the last quote (a
// JSON string's start), so a password with a space or a comma still counts.
// An address such as ops@example.test or git@host:repo has no colon before
// its "@", and a mention ({"text":"@here ..."}, "Alert: @channel") has no
// user or password right before it; both stay readable.
func mayHoldConfigCredential(s string) bool {
	if strings.Contains(s, "://") {
		return true
	}
	for at := 1; at < len(s); at++ {
		if s[at] != '@' || strings.ContainsRune(" \t\r\n\"'`", rune(s[at-1])) {
			continue
		}
		start := strings.LastIndexAny(s[:at], "\"'`@") + 1
		if strings.Contains(s[start:at], ":") {
			return true
		}
	}
	return false
}

// plainConfigURLPath reports whether every segment of an escaped URL path is
// a plain lowercase word (letters, '.', '-', '_') or a version tag such as
// v1, and so cannot hold a token. Anything else may be a secret: Telegram
// puts its bot token in the path, Discord and Slack their webhook tokens. A
// word longer than 15 letters is as likely an ntfy topic (whose name is its
// only secret) or a lowercase token as a word, and a segment of more than
// 24 characters is not plain either.
func plainConfigURLPath(path string) bool {
	for _, segment := range strings.Split(strings.Trim(path, "/"), "/") {
		if segment == "" {
			continue
		}
		if len(segment) > 24 {
			return false
		}
		for _, word := range configWordRuns(segment) {
			if len(word) > 15 {
				return false
			}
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

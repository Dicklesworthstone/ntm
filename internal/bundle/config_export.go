package bundle

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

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
		case hasConfigKeySuffix(name, urlConfigKeySuffixes):
			table[key] = scrubConfigAddress(value, inWebhook)
		default:
			table[key] = scrubConfigValue(value, inWebhook)
		}
	}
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

// maskConfigValue replaces every leaf under a credential key, keeping table
// keys and booleans (which only say whether something is on).
func maskConfigValue(value any) any {
	switch v := value.(type) {
	case string:
		if v == "" {
			return v
		}
	case bool:
		return v
	case map[string]any:
		for key, elem := range v {
			v[key] = maskConfigValue(elem)
		}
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

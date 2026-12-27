package pushreg

import "strings"

// localeAliases are the spec §4 tag aliases, considered after each exact match.
var localeAliases = map[string]string{
	"zh-cn": "zh-Hans", "zh-sg": "zh-Hans",
	"zh-tw": "zh-Hant", "zh-hk": "zh-Hant",
	"fil": "tl", "pt-br": "pt",
}

// NormalizeLocale maps a reported BCP-47 tag onto catalog: exact
// case-insensitive match, then aliases, repeated on successively shorter tags, else ""
// (meaning English copy). The returned value is the catalog's own spelling,
// so callers can key translation lookups on it directly.
func NormalizeLocale(tag string, catalog []string) string {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return ""
	}
	match := func(want string) string {
		for _, c := range catalog {
			if strings.EqualFold(c, want) {
				return c
			}
		}
		return ""
	}
	for tag != "" {
		if m := match(tag); m != "" {
			return m
		}
		if alias := localeAliases[strings.ToLower(tag)]; alias != "" {
			if m := match(alias); m != "" {
				return m
			}
		}
		i := strings.LastIndexByte(tag, '-')
		if i < 0 {
			break
		}
		tag = tag[:i]
		// Dropping the last extension subtag also drops its singleton:
		// fr-CA-u-hc shortens to fr-CA, not the incomplete fr-CA-u.
		if len(tag) >= 2 && tag[len(tag)-2] == '-' {
			tag = tag[:len(tag)-2]
		}
	}
	return ""
}

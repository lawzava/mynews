package feed

import (
	"html"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Keep the mirror's IDs, order and history bound. Never edit its item pointers.
func sanitize(doc Document) Document {
	out := Document{Version: version, Items: make([]*Item, 0, len(doc.Items))}
	for _, raw := range doc.Items {
		link := publicURL(raw.URL)
		if link == "" {
			continue
		}

		item := *raw
		item.URL = link
		item.Title = publicText(raw.Title)
		item.Summary = publicText(raw.Summary)

		if item.Title == "" {
			item.Title = "Story"
		}

		out.Items = append(out.Items, &item)
	}

	return out
}

// Ignore common headline punctuation in the check, not in the published
// text. Keep attached fragments, query strings and percent escapes suspect.
var headlinePunctuation = regexp.MustCompile(`\?["'”’)\]]*(\s|$)|\d%(\s|[.,;:!)]|$)|(^|\s)#\d+\b|\bc#(\s|$)`)

// Drop the entire field rather than guessing where a pasted link ends.
func publicText(text string) string {
	check := strings.ToLower(html.UnescapeString(text))
	if strings.ContainsAny(check, "?#%") {
		check = headlinePunctuation.ReplaceAllString(check, " ")
	}

	if strings.ContainsAny(check, "?#@%\\<>") || strings.Contains(check, "//") ||
		strings.Contains(check, "www.") || strings.Contains(check, "http:") || strings.Contains(check, "https:") ||
		strings.Contains(check, "&quest;") || strings.Contains(check, "&commat;") || strings.Contains(check, "&num;") {
		return ""
	}

	return text
}

func publicURL(raw string) string {
	src, err := url.Parse(raw)
	if err != nil || !publicHost(src.Hostname()) || !publicPath(src.Path) ||
		strings.Contains(strings.ToLower(src.RawPath), "%2f") {
		return ""
	}

	// Rebuild from the allowlist. Do not copy User, RawQuery, ForceQuery,
	// Fragment or RawFragment, even if a future input path admits userinfo.
	var link url.URL

	link.Scheme, link.Host, link.Path, link.RawPath = src.Scheme, src.Host, src.Path, src.RawPath

	clean := link.String()
	if !validURL(clean) {
		return ""
	}

	return clean
}

func publicPath(path string) bool {
	if strings.ContainsAny(path, "\\?#%") || strings.Contains(path, "//") ||
		!utf8.ValidString(path) || strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return false
	}

	for part := range strings.SplitSeq(path, "/") {
		// Allow a leading @ for handles, but not embedded email or credential syntax.
		if part == "." || part == ".." || strings.Contains(strings.TrimPrefix(part, "@"), "@") {
			return false
		}
	}

	return true
}

// Avoid browser-specific numeric hosts, ambiguous authorities and local names.
var domain = regexp.MustCompile(`^([a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.)+[a-zA-Z]{2,63}$`)

func publicHost(host string) bool {
	const maxDomain = 253

	ip, err := netip.ParseAddr(host)
	if err == nil && ip.Zone() == "" {
		ip = ip.Unmap()

		return ip.IsGlobalUnicast() && !ip.IsPrivate()
	}

	if len(host) > maxDomain || !domain.MatchString(host) {
		return false
	}

	host = strings.ToLower(host)

	return !strings.HasSuffix(host, ".localhost") && !strings.HasSuffix(host, ".local")
}

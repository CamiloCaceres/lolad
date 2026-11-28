package agentcfg

import (
	"fmt"
	"net/mail"
	"slices"
	"strings"

	"github.com/CamiloCaceres/lolad/internal/core"
)

// Who an email is from, for the mail watch. A sender counts as the operator
// or as a trusted sender only when the mail authenticates: the receiving
// server's Authentication-Results (the topmost one) says DMARC passed, or DKIM
// or SPF passed for the From domain. A From line alone proves nothing.
const (
	TrustOperator = "operator" // the user, from email.operator_emails
	TrustTrusted  = "trusted"  // someone in email.trusted_senders, not the user
	TrustExternal = "external" // anyone else, or a claimed sender that didn't authenticate
)

// Auth results reported by the watch.
const (
	AuthPass = "pass" // authenticated for the From domain
	AuthFail = "fail" // results present, none passing for the From domain
	AuthNone = "none" // no Authentication-Results header
)

// NormalizeTrustedSenders checks and tidies a trusted-sender list: each entry
// is an address (ana@example.com) or a whole domain (@example.com), lowercased,
// without duplicates.
func NormalizeTrustedSenders(in []string) ([]string, error) {
	out := []string{}
	for _, v := range in {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" {
			continue
		}
		if !validTrusted(v) {
			return nil, fmt.Errorf("%w: %q is not an email address or @domain", core.ErrInvalid, v)
		}
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out, nil
}

func validTrusted(v string) bool {
	if strings.ContainsAny(v, " \t\r\n<>\",;") {
		return false
	}
	if d, ok := strings.CutPrefix(v, "@"); ok {
		return validDomain(d)
	}
	local, d, ok := strings.Cut(v, "@")
	return ok && local != "" && validDomain(d)
}

func validDomain(d string) bool {
	return strings.Contains(d, ".") && !strings.ContainsAny(d, "@") && !strings.HasPrefix(d, ".") && !strings.HasSuffix(d, ".") && !strings.Contains(d, "..")
}

// TrustedMatch reports whether addr (a bare address) is on the list, by
// address or by its @domain.
func TrustedMatch(list []string, addr string) bool {
	addr = strings.ToLower(strings.TrimSpace(addr))
	_, domain, ok := strings.Cut(addr, "@")
	if !ok {
		return false
	}
	for _, v := range list {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == addr || v == "@"+domain {
			return true
		}
	}
	return false
}

// senderTrust is the watch's verdict on one email: its trust, its auth result,
// and what it claimed when it didn't authenticate ("operator", "trusted" or "").
func senderTrust(from, authResults string, operators map[string]bool, trusted []string) (trust, auth, claimed string) {
	addr, e := mail.ParseAddress(from)
	if e != nil {
		return TrustExternal, AuthNone, ""
	}
	a := strings.ToLower(addr.Address)
	auth = mailAuth(a, authResults)
	switch {
	case operators[a]:
		claimed = TrustOperator
	case TrustedMatch(trusted, a):
		claimed = TrustTrusted
	default:
		return TrustExternal, auth, ""
	}
	if auth != AuthPass {
		return TrustExternal, auth, claimed
	}
	return claimed, auth, ""
}

// mailAuth reads an Authentication-Results header for the From address addr.
// Pass needs dmarc=pass, or dkim=pass whose header.d (or header.i) domain
// aligns with addr's domain, or spf=pass whose smtp.mailfrom aligns.
func mailAuth(addr, header string) string {
	header = strings.TrimSpace(header)
	if header == "" {
		return AuthNone
	}
	_, from, _ := strings.Cut(addr, "@")
	results := 0
	// "authserv-id; method=result prop=value ...; method=result ..."
	parts := strings.Split(header, ";")
	for _, p := range parts[1:] {
		f := strings.Fields(stripComments(p))
		if len(f) == 0 {
			continue
		}
		method, result, ok := strings.Cut(strings.ToLower(f[0]), "=")
		if !ok {
			continue
		}
		props := map[string]string{}
		for _, kv := range f[1:] {
			if k, v, ok := strings.Cut(kv, "="); ok {
				props[strings.ToLower(k)] = strings.ToLower(strings.Trim(v, `"`))
			}
		}
		switch method {
		case "dmarc", "dkim", "spf":
			results++
		default:
			continue
		}
		if result != "pass" {
			continue
		}
		switch method {
		case "dmarc":
			if d := props["header.from"]; d == "" || aligned(d, from) {
				return AuthPass
			}
		case "dkim":
			d := props["header.d"]
			if d == "" {
				_, d, _ = strings.Cut(props["header.i"], "@")
			}
			if d != "" && aligned(d, from) {
				return AuthPass
			}
		case "spf":
			d := props["smtp.mailfrom"]
			if _, after, ok := strings.Cut(d, "@"); ok {
				d = after
			}
			if d != "" && aligned(d, from) {
				return AuthPass
			}
		}
	}
	if results == 0 {
		return AuthNone
	}
	return AuthFail
}

// aligned is DMARC's relaxed alignment without a public-suffix list: the
// domains are equal or one is a subdomain of the other.
func aligned(a, b string) bool {
	a, b = strings.TrimSuffix(strings.ToLower(a), "."), strings.TrimSuffix(strings.ToLower(b), ".")
	return a != "" && b != "" && (a == b || strings.HasSuffix(a, "."+b) || strings.HasSuffix(b, "."+a))
}

// stripComments drops RFC 5322 (comments), which providers put in
// Authentication-Results ("spf=pass (google.com: domain of ...)").
func stripComments(s string) string {
	var b strings.Builder
	depth := 0
	for _, r := range s {
		switch {
		case r == '(':
			depth++
		case r == ')' && depth > 0:
			depth--
		case depth == 0:
			b.WriteRune(r)
		}
	}
	return b.String()
}

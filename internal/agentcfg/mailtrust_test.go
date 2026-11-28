package agentcfg

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/CamiloCaceres/lolad/internal/core"
)

func TestMailAuth(t *testing.T) {
	for _, c := range []struct{ addr, header, want string }{
		{"a@example.com", "", AuthNone},
		{"a@example.com", "mx.example.org; none", AuthNone},
		{"a@example.com", "mx.google.com; dkim=pass header.i=@example.com header.s=s1; spf=pass (google.com: domain of a@example.com designates 1.2.3.4) smtp.mailfrom=a@example.com; dmarc=pass (p=NONE sp=NONE dis=NONE) header.from=example.com", AuthPass},
		{"a@example.com", "mx; dmarc=pass header.from=example.com", AuthPass},
		{"a@example.com", "mx; dmarc=pass", AuthPass},
		{"a@example.com", "mx; dmarc=pass header.from=other.example", AuthFail},
		{"a@example.com", "mx; dkim=pass header.d=mail.example.com", AuthPass},       // relaxed alignment
		{"a@mail.example.com", "mx; dkim=pass header.d=example.com", AuthPass},       // the other way
		{"a@example.com", "mx; dkim=pass header.d=attacker.example", AuthFail},       // signed, by someone else
		{"a@example.com", "mx; spf=pass smtp.mailfrom=b@attacker.example", AuthFail}, // envelope isn't the From
		{"a@example.com", "mx; spf=pass smtp.mailfrom=bounce.example.com", AuthPass},
		{"a@example.com", "mx; spf=fail smtp.mailfrom=a@example.com; dkim=fail header.d=example.com; dmarc=fail", AuthFail},
		{"a@example.com", "mx; SPF=Pass smtp.mailfrom=A@Example.COM", AuthPass},
		{"a@example.com", "mx; dkim=pass header.d=notexample.com", AuthFail},
		{"a@example.com", "mx; arc=pass", AuthNone},
	} {
		if got := mailAuth(c.addr, c.header); got != c.want {
			t.Errorf("mailAuth(%q, %q) = %s, want %s", c.addr, c.header, got, c.want)
		}
	}
}

func TestTrustedSenders(t *testing.T) {
	got, e := NormalizeTrustedSenders([]string{" Mario@ProdMain.com.co ", "@Partner.Example", "", "mario@prodmain.com.co"})
	if e != nil || !slices.Equal(got, []string{"mario@prodmain.com.co", "@partner.example"}) {
		t.Fatal(got, e)
	}
	for _, bad := range []string{"mario", "@", "@localhost", "a@b@c.com", "Mario <m@x.com>", "a@.com", "a,b@x.com"} {
		if _, e := NormalizeTrustedSenders([]string{bad}); !errors.Is(e, core.ErrInvalid) {
			t.Errorf("%q accepted", bad)
		}
	}
	list := []string{"mario@prodmain.com.co", "@partner.example"}
	for addr, want := range map[string]bool{"Mario@prodmain.com.co": true, "ana@partner.example": true, "ana@sub.partner.example": false, "luis@prodmain.com.co": false, "nobody": false} {
		if TrustedMatch(list, addr) != want {
			t.Errorf("TrustedMatch(%q) != %v", addr, want)
		}
	}
	ops := map[string]bool{"boss@example.com": true}
	pass := "mx; dmarc=pass"
	for _, c := range []struct{ from, header, trust, auth, claimed string }{
		{"Boss <boss@example.com>", pass, TrustOperator, AuthPass, ""},
		{"Boss <boss@example.com>", "", TrustExternal, AuthNone, TrustOperator},
		{"ana@partner.example", pass, TrustTrusted, AuthPass, ""},
		{"ana@partner.example", "mx; dmarc=fail", TrustExternal, AuthFail, TrustTrusted},
		{"x@else.example", pass, TrustExternal, AuthPass, ""},
		{"not an address", pass, TrustExternal, AuthNone, ""},
	} {
		trust, auth, claimed := senderTrust(c.from, c.header, ops, list)
		if trust != c.trust || auth != c.auth || claimed != c.claimed {
			t.Errorf("senderTrust(%q, %q) = %s %s %q", c.from, c.header, trust, auth, claimed)
		}
	}
}

// TestEmailTrustedSendersSaved: the list lives in lolabot.yaml email.trusted_senders,
// tidied on save, and a bad entry is refused.
func TestEmailTrustedSendersSaved(t *testing.T) {
	d := newDir(t)
	put(t, d.root, "lolabot.yaml", "agent: {name: Test}\nemail:\n  accounts: []\n  operator_emails: [boss@example.com]\nruntime:\n  harness: claude\n")
	s, e := d.Email("")
	if e != nil || s.TrustedSenders == nil || len(s.TrustedSenders) != 0 {
		t.Fatalf("%+v %v", s.TrustedSenders, e)
	}
	s.TrustedSenders = []string{"Mario@ProdMain.com.co", "@partner.example"}
	if _, e = d.SaveEmail("", s); e != nil {
		t.Fatal(e)
	}
	b, _ := os.ReadFile(filepath.Join(d.root, "lolabot.yaml"))
	if !strings.Contains(string(b), "trusted_senders:\n        - mario@prodmain.com.co\n        - '@partner.example'") && !strings.Contains(string(b), "trusted_senders:\n    - mario@prodmain.com.co\n    - '@partner.example'") {
		t.Fatal(string(b))
	}
	if s, e = d.Email(""); e != nil || !slices.Equal(s.TrustedSenders, []string{"mario@prodmain.com.co", "@partner.example"}) || !slices.Equal(s.OperatorEmails, []string{"boss@example.com"}) {
		t.Fatalf("%+v %v", s, e)
	}
	s.TrustedSenders = []string{"Mario <mario@prodmain.com.co>"}
	if _, e = d.SaveEmail("", s); !errors.Is(e, core.ErrInvalid) {
		t.Fatal("bad entry saved", e)
	}
}

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/CamiloCaceres/lolad/internal/core"
)

// TestTrustedSendersCLI: `lolad email <agent> trusted|trust|untrust` reads the
// agent's email settings and writes back only the changed list, keeping the
// rest (accounts, operator addresses, the watch) as they were.
func TestTrustedSendersCLI(t *testing.T) {
	cur := core.EmailSettings{Accounts: []core.EmailAccount{{Address: "mechita@example.org", PasswordSet: true}}, OperatorEmails: []string{"milo@example.com"}, TrustedSenders: []string{"@partner.example"}, Watch: "lolad", WatchAccount: "mechita@example.org", Every: "2m"}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agents/mechita/email" {
			t.Errorf("path %s", r.URL.Path)
		}
		if r.Method == "PUT" {
			var in core.EmailSettings
			json.NewDecoder(r.Body).Decode(&in)
			if !slices.Equal(in.OperatorEmails, cur.OperatorEmails) || in.Watch != "lolad" || len(in.Accounts) != 1 || in.Accounts[0].Password != "" {
				t.Errorf("PUT changed more than the list: %+v", in)
			}
			cur.TrustedSenders = in.TrustedSenders
		}
		json.NewEncoder(w).Encode(cur)
	}))
	defer s.Close()
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		e := settingsCommand(context.Background(), s.URL, append([]string{"email", "mechita"}, args...), strings.NewReader(""), &out)
		return out.String(), e
	}
	if out, e := run("trust", "Mario@ProdMain.com.co", "@partner.example"); e != nil || !strings.Contains(out, `["@partner.example","mario@prodmain.com.co"]`) {
		t.Fatal(out, e)
	}
	if out, e := run("untrust", "@partner.example"); e != nil || !strings.Contains(out, `["mario@prodmain.com.co"]`) {
		t.Fatal(out, e)
	}
	if _, e := run("untrust", "nobody@example.com"); e == nil {
		t.Fatal("removed someone who wasn't trusted")
	}
	if out, e := run("trusted"); e != nil || !strings.Contains(out, `{"trusted_senders":["mario@prodmain.com.co"]}`) {
		t.Fatal(out, e)
	}
	if out, e := run("untrust", "mario@prodmain.com.co"); e != nil || !strings.Contains(out, `{"trusted_senders":[]}`) {
		t.Fatal(out, e)
	}
	if _, e := run("trust"); e == nil {
		t.Fatal("trust with no one accepted")
	}
}

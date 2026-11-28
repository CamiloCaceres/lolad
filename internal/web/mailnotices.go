package web

import (
	"cmp"
	"context"
	"net/http"
	"time"
)

// MailNotice is an email one of the user's agents got from someone who isn't
// the user or a trusted sender. The agent hasn't seen it: Home shows it until
// the user passes it on, trusts the sender, or ignores it.
type MailNotice struct {
	Key     string    `json:"key"`
	Agent   string    `json:"agent"`   // slug
	Account string    `json:"account"` // the agent's mailbox
	From    string    `json:"from"`    // as the email gives it: "Mario <mario@example.com>"
	Address string    `json:"address"` // bare, lowercased
	Subject string    `json:"subject"`
	At      time.Time `json:"at"`
	Auth    string    `json:"auth,omitempty"`    // pass | fail | none
	Claimed string    `json:"claimed,omitempty"` // operator | trusted: the From line claimed it, authentication didn't back it
}

// MailNotices is optional on a Service: when present Home lists these emails.
type MailNotices interface {
	MailNotices(ctx context.Context) ([]MailNotice, error) // still open, newest first
	PassMail(ctx context.Context, key string) error        // the agent gets it as outside content
	TrustMailSender(ctx context.Context, key string) error // add the sender to the agent's trusted senders, then pass it
	IgnoreMail(ctx context.Context, key string) error
}

type mailNoticeView struct {
	MailNotice
	AgentDisplay, Sender string
	Forged               bool // claimed to be the user or a trusted sender and didn't authenticate
}

func (s *server) mailNotices(ctx context.Context, agents map[string]string) []mailNoticeView {
	n, ok := s.svc.(MailNotices)
	if !ok {
		return nil
	}
	list, err := n.MailNotices(ctx)
	if err != nil {
		return nil
	}
	out := make([]mailNoticeView, 0, len(list))
	for _, m := range list {
		out = append(out, mailNoticeView{MailNotice: m, AgentDisplay: cmp.Or(agents[m.Agent], m.Agent), Sender: cmp.Or(m.Address, m.From), Forged: m.Claimed != ""})
	}
	return out
}

func (s *server) mailNoticeAction(w http.ResponseWriter, r *http.Request) {
	n, ok := s.svc.(MailNotices)
	if !ok {
		http.NotFound(w, r)
		return
	}
	act := map[string]func(context.Context, string) error{"pass": n.PassMail, "trust": n.TrustMailSender, "ignore": n.IgnoreMail}[r.PathValue("action")]
	if act == nil {
		http.NotFound(w, r)
		return
	}
	if err := act(r.Context(), r.FormValue("key")); err != nil {
		s.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

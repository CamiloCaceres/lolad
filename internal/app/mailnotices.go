package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CamiloCaceres/lolad/internal/agentcfg"
	"github.com/CamiloCaceres/lolad/internal/core"
	"github.com/CamiloCaceres/lolad/internal/supervisor"
	"github.com/CamiloCaceres/lolad/internal/web"
)

// Mail notices: an email the mail watch found for one of the user's agents
// from someone who isn't the user or a trusted sender (or who claimed to be
// and didn't authenticate). The agent isn't woken; the user is told once per
// email (Home, an event and the ntfy push) and decides: pass it to the agent
// as outside content, always trust the sender, or ignore it.

var _ web.MailNotices = (*App)(nil)

const (
	mailNoticesFile = "mail-notices.json"
	mailNoticeLimit = 500 // the oldest settled notices go first
)

type mailNotice struct {
	web.MailNotice
	ID    string `json:"id"`              // for email.sh read
	State string `json:"state,omitempty"` // "" open | passed | trusted | ignored
}

type mailNotices struct {
	mu   sync.Mutex
	path string
}

func (a *App) mailNoticeStore() *mailNotices {
	a.mailOnce.Do(func() { a.mail = &mailNotices{path: filepath.Join(a.Config.StateDir, mailNoticesFile)} })
	return a.mail
}

func (s *mailNotices) load() ([]mailNotice, error) {
	b, e := os.ReadFile(s.path)
	if errors.Is(e, os.ErrNotExist) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	var v []mailNotice
	return v, json.Unmarshal(b, &v)
}

func (s *mailNotices) save(v []mailNotice) error {
	if n := len(v) - mailNoticeLimit; n > 0 {
		kept := v[:0]
		for _, m := range v {
			if n > 0 && m.State != "" {
				n--
				continue
			}
			kept = append(kept, m)
		}
		v = kept
	}
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	return writeFileAtomic(s.path, b)
}

// noticeMailer is the supervisor's Mailer: the mail provider, plus the
// MailNotices hook that hands undelivered emails to the App.
type noticeMailer struct {
	core.Mailer
	a *App
}

func (n noticeMailer) ExternalMail(ctx context.Context, m supervisor.ExternalMail) {
	n.a.ExternalMail(ctx, m)
}

func mailNoticeKey(m supervisor.ExternalMail) string {
	id := strconv.FormatUint(uint64(m.UID), 10)
	if m.UID == 0 { // a watch that doesn't report UIDs
		id = m.ID + "\x00" + m.From + "\x00" + m.Subject + "\x00" + m.Date
	}
	sum := sha256.Sum256([]byte(m.Agent.Name + "\x00" + strings.ToLower(m.Account) + "\x00" + id))
	return hex.EncodeToString(sum[:12])
}

// ExternalMail records one email the watch didn't deliver and tells the user,
// once: the same email is never noticed twice, across restarts too.
func (a *App) ExternalMail(_ context.Context, m supervisor.ExternalMail) {
	store := a.mailNoticeStore()
	store.mu.Lock()
	defer store.mu.Unlock()
	list, e := store.load()
	if e != nil {
		a.RecordEvent(core.Event{Kind: "error", Detail: "mail notices: " + e.Error()})
		return
	}
	key := mailNoticeKey(m)
	if slices.ContainsFunc(list, func(n mailNotice) bool { return n.Key == key }) {
		return
	}
	n := mailNotice{ID: m.ID, MailNotice: web.MailNotice{Key: key, Agent: m.Agent.Name, Account: m.Account, From: oneLine(m.From), Subject: oneLine(m.Subject), At: time.Now(), Auth: m.Auth, Claimed: m.Claimed}}
	if addr, e := mail.ParseAddress(m.From); e == nil {
		n.Address = strings.ToLower(addr.Address)
	}
	if n.Subject == "" {
		n.Subject = "(no subject)"
	}
	if e = store.save(append(list, n)); e != nil {
		a.RecordEvent(core.Event{Kind: "error", Detail: "mail notices: " + e.Error()})
		return
	}
	title := cmp.Or(m.Agent.Display, m.Agent.Name) + " got an email from " + cmp.Or(n.Address, n.From) + ": " + n.Subject
	a.RecordEvent(core.Event{Agent: m.Agent.Name, Kind: "email", Detail: title})
	a.push(title, "email notification")
}

// MailNotices lists the open notices, newest first, for agents that still exist.
func (a *App) MailNotices(context.Context) ([]web.MailNotice, error) {
	store := a.mailNoticeStore()
	store.mu.Lock()
	defer store.mu.Unlock()
	list, e := store.load()
	if e != nil {
		return nil, e
	}
	var out []web.MailNotice
	for _, n := range list {
		if n.State != "" {
			continue
		}
		if _, e := a.Registry.Get(n.Agent); e != nil {
			continue
		}
		out = append(out, n.MailNotice)
	}
	slices.SortFunc(out, func(x, y web.MailNotice) int { return y.At.Compare(x.At) })
	return out, nil
}

// settle finds open notice key, runs act on it and records state. A notice
// already settled (another tab, a double click) is not an error and act
// doesn't run again.
func (a *App) settleMail(key, state string, act func(mailNotice) error) error {
	store := a.mailNoticeStore()
	store.mu.Lock()
	defer store.mu.Unlock()
	list, e := store.load()
	if e != nil {
		return e
	}
	i := slices.IndexFunc(list, func(n mailNotice) bool { return n.Key == key })
	if i < 0 {
		return fmt.Errorf("%w: that email notice", core.ErrNotFound)
	}
	if list[i].State != "" {
		return nil
	}
	if act != nil {
		if e = act(list[i]); e != nil {
			return e
		}
	}
	list[i].State = state
	if e = store.save(list); e != nil {
		return e
	}
	a.RecordEvent(core.Event{Agent: list[i].Agent, Kind: "email", Detail: "email from " + cmp.Or(list[i].Address, list[i].From) + " " + state})
	return nil
}

func (a *App) passMail(n mailNotice) error {
	agent, e := a.Registry.Get(n.Agent)
	if e != nil {
		return e
	}
	m := supervisor.ExternalMail{Agent: agent, Account: n.Account, ID: n.ID, From: n.From, Subject: n.Subject}
	_, e = a.Provider.Send(context.Background(), "lolad", core.Outgoing{To: n.Agent, Subject: "Email: " + n.Subject, Body: supervisor.PassedMailText(m, ""), Type: "notification"})
	return e
}

// PassMail gives the agent the email, as content from an outside sender.
func (a *App) PassMail(_ context.Context, key string) error {
	return a.settleMail(key, "passed", a.passMail)
}

// TrustMailSender adds the sender to the agent's trusted senders (their
// authenticated mail wakes the agent from now on) and passes this email.
// Not for an email that claimed a trusted address and failed the check.
func (a *App) TrustMailSender(ctx context.Context, key string) error {
	return a.settleMail(key, "trusted", func(n mailNotice) error {
		if n.Claimed != "" || n.Address == "" {
			return fmt.Errorf("%w: this email didn't pass the sender check, so its sender can't be trusted from it", core.ErrInvalid)
		}
		if e := a.trustSender(ctx, n.Agent, n.Address); e != nil {
			return e
		}
		return a.passMail(n)
	})
}

// IgnoreMail closes the notice; the agent never gets the email.
func (a *App) IgnoreMail(_ context.Context, key string) error {
	return a.settleMail(key, "ignored", nil)
}

func (a *App) trustSender(ctx context.Context, agent, addr string) error {
	s, e := a.Email(ctx, agent)
	if e != nil {
		return e
	}
	if agentcfg.TrustedMatch(s.TrustedSenders, addr) {
		return nil
	}
	s.TrustedSenders = append(s.TrustedSenders, addr)
	_, e = a.SaveEmail(ctx, agent, s)
	return e
}

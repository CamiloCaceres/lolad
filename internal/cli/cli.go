// Package cli implements the HTTP client and daemon entry points.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/CamiloCaceres/lolad/internal/app"
	"github.com/CamiloCaceres/lolad/internal/core"
	"github.com/CamiloCaceres/lolad/internal/harness"
	"github.com/CamiloCaceres/lolad/internal/hooks"
	"github.com/CamiloCaceres/lolad/internal/msgcli"
	"github.com/CamiloCaceres/lolad/internal/registry"
	"github.com/CamiloCaceres/lolad/internal/tmux"
)

var Version = "0.1.0"

const help = `lolad — agent daemon and mail
  serve [--supervised]          run the daemon (--supervised restarts it after crashes)
  service install|uninstall|status|start|stop [--json]   start lolad at login
  pair [--name device]           create a single-use pairing code
  devices [ls|rm <id>]           list or revoke devices
  doctor [--json]               check daemon setup
  connect invite|accept         pair with another lolad (accept reads stdin)
  connections | approvals       list peers or sender approvals
  connect share|unshare|pause|resume|rm <provider> [agent] [--with address]...
  approve|block <peer> <remote> <local>
  hub join <url> --handle <name>  join a hub (sign-up code on stdin)
  hub status | hub leave        hub membership
  ls | status <agent>           inspect the fleet
  start|stop|interrupt <agent>  control an agent
  restart [--fresh] <agent>     restart/resume or start fresh
  attach [--read-only] <agent>  attach to the private tmux session
  capture <agent> [--lines N]   inspect terminal output
  logs [agent] [--limit N]      lifecycle events
  send <agent> <text>           send mail as the user
  new <name> --harness claude|codewhale [--model M] [--dir D]
      [--slug S] [--role R] [--on-wake TEXT] [--mission TEXT]
      [--team T] [--head] [--start] [--permissions bypass|default]
  adopt <dir> --harness claude|codewhale [--slug S] [--model M]
  org show | org check <from> <to> | org put (JSON on stdin)
  model <agent> [<model>]        inspect or set the model
  skills <agent> [mode inherit|barebones | add <id> | rm <id>]
  env <agent> [ls | set KEY | rm KEY]  set reads the value from stdin
  global-env [ls | set KEY | rm KEY]   env shared by all agents (e.g. DEEPSEEK_API_KEY); value on stdin
  email <agent> [show | test <address> | provision [address] | rotate | detach]
  email <agent> trusted | trust <address|@domain>... | untrust <address|@domain>...
                       trusted senders: their verified mail wakes the agent, marked
                       as from them, not you; anyone else's waits on Home for you
  email ls | provider [set-token]  set-token reads the token from stdin
  reload | version
  msg ...                      agent-side signed AMP client
  hook <event>                 harness hook (JSON on stdin)
  env-export                   agent env file as shell (run before each Bash command)
Environment: LOLAD_URL, LOLAD_CONFIG, LOLAD_STATE
`

// options accepts flags before or after positional arguments.
func options(args []string) ([]string, map[string]string, error) {
	p := []string{}
	o := map[string]string{}
	bools := map[string]bool{"fresh": true, "start": true, "head": true, "read-only": true}
	allowed := map[string]bool{}
	for _, k := range strings.Fields("fresh start head read-only harness model dir slug role user on-wake mission team permissions lines limit subject priority type in-reply-to decision") {
		allowed[k] = true
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") {
			p = append(p, a)
			continue
		}
		k, v, has := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		if !allowed[k] {
			return nil, nil, fmt.Errorf("unknown option --%s", k)
		}
		if bools[k] && !has {
			v = "true"
		} else if !has {
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("--%s needs a value", k)
			}
			i++
			v = args[i]
		}
		o[k] = v
	}
	return p, o, nil
}
func request(ctx context.Context, base, method, path string, body any, out io.Writer) error {
	var b io.Reader
	if body != nil {
		data, e := json.Marshal(body)
		if e != nil {
			return e
		}
		b = bytes.NewReader(data)
	}
	r, e := http.NewRequestWithContext(ctx, method, base+path, b)
	if e != nil {
		return e
	}
	r.Header.Set("Content-Type", "application/json")
	resp, e := (&http.Client{Timeout: 5 * time.Minute}).Do(r)
	if e != nil {
		return fmt.Errorf("cannot reach lolad at %s: %w; start it with 'lolad serve'", base, e)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	_, e = io.Copy(out, resp.Body)
	return e
}
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		fmt.Fprint(stdout, help)
		return 0
	}
	if args[0] == "msg" {
		return msgcli.Run(ctx, args[1:], stdout, stderr)
	}
	if args[0] == "hook" {
		if len(args) != 2 {
			fmt.Fprintln(stderr, "usage: lolad hook <event>")
			return 1
		}
		return hooks.Run(ctx, args[1], stdin, stdout, os.Getenv)
	}
	if args[0] == "env-export" {
		text, e := harness.EnvExport(os.Getenv)
		if e != nil {
			fmt.Fprintln(stderr, "lolad:", e)
			return 1
		}
		fmt.Fprint(stdout, text)
		return 0
	}
	if args[0] == "tmux-probe-agent" {
		return tmuxProbeAgent(stdin, stdout)
	}
	if args[0] == "exec-env" {
		e := tmux.ExecEnv(args[1:])
		fmt.Fprintln(stderr, "lolad:", e)
		return 127
	}
	if args[0] == "version" {
		fmt.Fprintln(stdout, Version)
		return 0
	}
	var e error
	if args[0] == "serve" {
		e = serveCommand(ctx, args[1:], stdout, stderr)
	} else if args[0] == "service" {
		e = serviceCommand(ctx, args[1:], stdout)
	} else if args[0] == "doctor" && wantsJSON(args[1:]) {
		e = doctorJSON(ctx, stdout)
	} else {
		e = command(ctx, args, stdin, stdout)
	}
	if e != nil {
		fmt.Fprintln(stderr, "lolad:", e)
		return 1
	}
	return 0
}
func command(ctx context.Context, args []string, stdin io.Reader, out io.Writer) error {
	c, e := registry.LoadConfig("")
	if e != nil {
		return e
	}
	if args[0] == "global-env" {
		return globalEnvCommand(c.StateDir, args[1:], stdin, out)
	}
	base := strings.TrimRight(os.Getenv("LOLAD_URL"), "/")
	if base == "" {
		base = app.URL(c.Listen)
	}
	switch args[0] {
	case "connect", "connections", "approvals", "approve", "block":
		return federationCommand(ctx, base, args, stdin, out)
	case "hub":
		return hubCommand(ctx, base, args, stdin, out)
	case "pair", "devices", "doctor":
		return remoteCommand(ctx, base, c, args, out)
	case "model", "skills", "env", "email":
		return settingsCommand(ctx, base, args, stdin, out)
	}
	p, o, e := options(args[1:])
	if e != nil {
		return e
	}
	need := func(n int) error {
		if len(p) != n {
			return fmt.Errorf("%s expects %d argument(s); run lolad help", args[0], n)
		}
		return nil
	}
	agent := func() string { return url.PathEscape(p[0]) }
	method, path := "GET", ""
	var body any
	switch args[0] {
	case "ls":
		if e = need(0); e != nil {
			return e
		}
		path = "/api/agents"
	case "status":
		if e = need(1); e != nil {
			return e
		}
		path = "/api/agents/" + agent()
	case "start", "stop", "restart", "interrupt":
		if e = need(1); e != nil {
			return e
		}
		method = "POST"
		path = "/api/agents/" + agent() + "/" + args[0]
		if o["fresh"] == "true" {
			path += "?fresh=true"
		}
	case "logs":
		if len(p) > 1 {
			return fmt.Errorf("logs expects at most one agent")
		}
		path = "/api/events?limit=" + url.QueryEscape(o["limit"])
		if len(p) == 1 {
			path += "&agent=" + url.QueryEscape(p[0])
		}
	case "capture":
		if e = need(1); e != nil {
			return e
		}
		path = "/api/agents/" + agent() + "/capture?lines=" + url.QueryEscape(o["lines"])
	case "send":
		if e = need(2); e != nil {
			return e
		}
		method = "POST"
		path = "/api/mail/send"
		context := map[string]any{"userchat": core.UserChat{Kind: "say"}}
		if o["decision"] != "" {
			context["userchat"] = core.UserChat{Kind: "decision", Decision: o["decision"]}
		}
		subject := o["subject"]
		if subject == "" {
			subject = subjectFromText(p[1])
		}
		body = core.Outgoing{To: p[0], Body: p[1], Subject: subject, Priority: o["priority"], Type: o["type"], InReplyTo: o["in-reply-to"], Context: context}
	case "new":
		if e = need(1); e != nil {
			return e
		}
		method = "POST"
		path = "/api/create"
		body = core.CreateRequest{Name: p[0], Slug: o["slug"], Dir: o["dir"], Role: o["role"], User: o["user"], Harness: core.Harness(o["harness"]), Model: o["model"], Permissions: core.Permissions(o["permissions"]), OnWake: o["on-wake"], Mission: o["mission"], Team: o["team"], Head: o["head"] == "true", Start: o["start"] == "true"}
	case "adopt":
		if e = need(1); e != nil {
			return e
		}
		method = "POST"
		path = "/api/adopt"
		autostart := o["start"] == "true"
		body = core.AdoptRequest{Dir: p[0], Slug: o["slug"], Runtime: core.Runtime{Autostart: &autostart, Harness: core.Harness(o["harness"]), Model: o["model"], Permissions: core.Permissions(o["permissions"]), OnWake: o["on-wake"]}}
	case "reload":
		if e = need(0); e != nil {
			return e
		}
		method = "POST"
		path = "/api/reload"
	case "org":
		if len(p) == 1 && p[0] == "show" {
			path = "/api/org"
		} else if len(p) == 3 && p[0] == "check" {
			path = "/api/org/check?from=" + url.QueryEscape(p[1]) + "&to=" + url.QueryEscape(p[2])
		} else if len(p) == 1 && p[0] == "put" {
			method = "PUT"
			path = "/api/org"
			var org core.Org
			if e = json.NewDecoder(stdin).Decode(&org); e != nil {
				return e
			}
			body = org
		} else {
			return fmt.Errorf("usage: lolad org show|check <from> <to>|put")
		}
	case "attach":
		if e = need(1); e != nil {
			return e
		}
		if e = request(ctx, base, "GET", "/api/agents/"+agent(), nil, io.Discard); e != nil {
			return e
		}
		mux := c.TmuxBin
		if mux == "" {
			mux = tmux.DefaultBinary()
		}
		bin, e := exec.LookPath(mux)
		if e != nil {
			return e
		}
		socket := c.TmuxSocket
		if socket == "" {
			socket = "lolad"
		}
		argv := []string{"tmux", "-L", socket, "attach", "-t", "=" + p[0]}
		if o["read-only"] == "true" {
			argv = append(argv, "-r")
		}
		return attachProcess(bin, argv)
	default:
		return fmt.Errorf("unknown command %q; run lolad help", args[0])
	}
	if args[0] == "status" || args[0] == "ls" {
		var b bytes.Buffer
		if e := request(ctx, base, method, path, body, &b); e != nil {
			return e
		}
		if _, e := out.Write(b.Bytes()); e != nil {
			return e
		}
		if args[0] == "ls" {
			var fleet []json.RawMessage
			if json.Unmarshal(b.Bytes(), &fleet) == nil {
				for _, v := range fleet {
					pendingHint(v, out)
				}
			}
		} else {
			pendingHint(b.Bytes(), out)
		}
		return nil
	}
	return request(ctx, base, method, path, body, out)
}

// serveCommand wires single-instance, logging and the optional watchdog around serve.
func serveCommand(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	supervised := false
	for _, a := range args {
		if a != "--supervised" {
			return fmt.Errorf("usage: lolad serve [--supervised]")
		}
		supervised = true
	}
	c, e := registry.LoadConfig("")
	if e != nil {
		return e
	}
	log, closeLog := daemonLog(c.StateDir, stderr)
	defer closeLog()
	if supervised {
		ctx, cancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer cancel()
		defer writePIDFile(filepath.Join(c.StateDir, "supervisor.pid"))()
		if rc := supervise(ctx, defaultSuperviseOptions(serveChild, log)); rc != 0 {
			return fmt.Errorf("supervisor gave up; see %s", filepath.Join(app.LogDir(c.StateDir), "daemon.log"))
		}
		return nil
	}
	lock, e := acquireInstanceLock(filepath.Join(c.StateDir, "lolad.lock"))
	if errors.Is(e, errLocked) {
		fmt.Fprintln(stdout, "already running at", serveURL(c))
		return nil
	}
	if e != nil {
		return e
	}
	defer lock.Release()
	return serve(ctx, log)
}

// serveURL is the URL to report for a running daemon.
func serveURL(c registry.Config) string { return app.URL(c.Listen) }

// daemonLog returns stderr on a terminal (or for non-file writers) and a
// rotated <state>/logs/daemon.log otherwise.
func daemonLog(stateDir string, stderr io.Writer) (io.Writer, func()) {
	f, ok := stderr.(*os.File)
	if !ok || isTerminal(f) {
		return stderr, func() {}
	}
	l, err := app.OpenLog(app.LogDir(stateDir), "daemon.log", app.LogMaxBytes, app.LogFiles)
	if err != nil {
		return stderr, func() {}
	}
	return l, func() { l.Close() }
}

// isTerminal reports whether f is an interactive character device (not /dev/null).
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	if null, err := os.Stat(os.DevNull); err == nil && os.SameFile(info, null) {
		return false
	}
	return true
}

func serve(parent context.Context, log io.Writer) error {
	ctx, cancel := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer cancel()
	// The dashboard port is settled before the app is built: when it moves
	// to a free port (listenLocal), the app must read the saved address.
	cfgPath := registry.ConfigPath()
	c, e := registry.LoadConfig(cfgPath)
	if e != nil {
		return e
	}
	if e = app.ValidateListeners(c.Listen, c.Remote.Listen, c.Remote.PublicURL); e != nil {
		return e
	}
	var local net.Listener
	if c.Listen != "" {
		if local, e = listenLocal(cfgPath, c.Listen, log, fallbackPorts(), loladOnPort); e != nil {
			return e
		}
	}
	// The dashboard port answers while the app is built (startup.go): reading
	// the agent folders can wait on a macOS permission dialog for as long as
	// nobody answers it.
	gate := newStartup(Version, c.StateDir, time.Now())
	gate.probe(startupFolders(c), nil)
	built := make(chan struct{})
	go gate.watch(log, built)
	serveDone := make(chan error, 2)
	var early *http.Server
	if local != nil {
		early = &http.Server{Handler: gate, BaseContext: func(net.Listener) context.Context { return ctx }, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 64 << 10}
		go func() { serveDone <- early.Serve(local) }()
	}
	a, e := app.New(ctx, cfgPath)
	close(built)
	if e != nil {
		if early != nil {
			early.Close()
		}
		return e
	}
	defer a.Close()
	if isTerminal(os.Stdin) {
		a.RestartMode = "manual" // nothing starts lolad again after a rename
	}
	if e = app.ValidateListeners(a.Config.Listen, a.Config.Remote.Listen, a.Config.Remote.PublicURL); e != nil {
		if early != nil {
			early.Close()
		}
		return e
	}
	logger := slog.New(slog.NewTextHandler(log, nil))
	var servers []*http.Server
	var listeners []net.Listener
	for i, addr := range []string{c.Listen, a.Config.Remote.Listen} {
		if addr == "" {
			continue
		}
		remote := len(servers) > 0
		if i == 0 {
			// Already serving (the startup gate): from now on it hands
			// every request to the dashboard.
			gate.Ready(a.Handler(remote, Version, logger))
			listeners = append(listeners, local)
			servers = append(servers, early)
			continue
		}
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			for _, srv := range servers {
				srv.Close()
			}
			return err
		}
		listeners = append(listeners, listener)
		servers = append(servers, &http.Server{Handler: a.Handler(remote, Version, logger), BaseContext: func(net.Listener) context.Context { return ctx }, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 64 << 10})
	}
	runDone := make(chan error, 1)
	go func() { runDone <- a.Run(ctx) }()
	backupDone := make(chan struct{})
	go func() { defer close(backupDone); a.Backups(ctx, logger) }()
	for i, srv := range servers {
		if srv != early {
			go func() { serveDone <- srv.Serve(listeners[i]) }()
		}
		fmt.Fprintln(log, "lolad listening on", listeners[i].Addr())
	}
	select {
	case <-ctx.Done():
	case e = <-serveDone:
		cancel()
	case e = <-runDone:
		cancel()
		runDone <- e
	case <-a.RestartRequested():
		// A rename finishes at the next start; the non-zero exit makes the
		// service manager (or the desktop app) start lolad again.
		e = app.ErrRestart
	}
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	var se error
	for _, srv := range servers {
		if err := srv.Shutdown(shutdown); err != nil {
			_ = srv.Close()
			se = errors.Join(se, err)
		}
	}
	<-runDone
	<-backupDone
	if ctx.Err() != nil && errors.Is(e, context.Canceled) {
		e = nil
	}
	if e != nil && !errors.Is(e, http.ErrServerClosed) {
		return e
	}
	return se
}

// subjectFromText uses a readable first line without splitting Unicode characters.
func subjectFromText(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	runes := []rune(strings.TrimSpace(line))
	if len(runes) > 80 {
		runes = runes[:80]
	}
	return string(runes)
}

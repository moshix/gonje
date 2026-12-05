// Copyright 2026 by moshix

package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"gonje/internal/config"
	"gonje/internal/instance"
	"gonje/internal/logx"
	"gonje/internal/nje/link"
	"gonje/internal/node"
)

// cliOpts are the parsed command line.
type cliOpts struct {
	config  string
	logPath string
	split   optBool
	version bool
	wait    int      // -w: seconds to wait for the first command response
	via     string   // -via: batch target is reached through this direct link
	mode    string   // "" = interactive, else send|cmd|msg (batch)
	args    []string // batch operands
	// opts: the -o strings (config tokens), in order; explicit: -c/-f
	// named the config file (then it must exist even with -o).
	opts     optList
	explicit bool
}

// optList collects a repeatable string flag (-o).
type optList []string

func (l *optList) String() string     { return strings.Join(*l, " ") }
func (l *optList) Set(v string) error { *l = append(*l, v); return nil }

// expandOptions pulls every -o (or --o) group out of the command line,
// wherever it is, so -o works without quotes:
//
//	gonje -o local_node=X remote_host_name=Y remote_host_addr=h -split=false
//	gonje -c msg Y HERC01 hello -o local_node=X ...
//
// After -o every argument that holds a key=value token is taken (also
// several tokens in one argument, split on blanks and commas, so the
// quoted form and a=1,b=2 still work) until an argument that starts
// with '-' or has no '='. A token with an unknown key is an error (a
// typo must not end -o silently). Bare words inside a taken argument
// (route=X,A,B) are left to the config parser. The groups come back as
// "-o <arg>" pairs in front of the remaining arguments, in order.
func expandOptions(args []string) ([]string, error) {
	var opts, rest []string
	for i := 0; i < len(args); i++ {
		if args[i] != "-o" && args[i] != "--o" {
			rest = append(rest, args[i])
			continue
		}
		n := 0
		for i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && strings.Contains(args[i+1], "=") {
			i++
			for _, f := range strings.FieldsFunc(args[i], func(r rune) bool {
				return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == ','
			}) {
				k, _, ok := strings.Cut(f, "=")
				if ok && !config.IsKey(k) {
					return nil, fmt.Errorf("-o: unknown key in %q", config.MaskSecrets(f))
				}
			}
			opts = append(opts, "-o", args[i])
			n++
		}
		if n == 0 {
			return nil, fmt.Errorf("-o needs key=value tokens")
		}
	}
	return append(opts, rest...), nil
}

// parseArgs reads the command line. -c is the config file, except that
// "-c send|cmd|msg" selects batch mode (the user's syntax); -f names the
// config file in both modes.
func parseArgs(args []string, stderr io.Writer) (*cliOpts, error) {
	o := &cliOpts{}
	args, err := expandOptions(args)
	if err != nil {
		return nil, err
	}
	fs := flag.NewFlagSet("gonje", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c := fs.String("c", "", "config file, or batch action send|cmd|msg")
	f := fs.String("f", "", "config file (default gonje.cnf)")
	fs.StringVar(&o.logPath, "log", "gonje.log", "log file")
	fs.Var(&o.split, "split", "start in split view (-split=false: single pane; default from config)")
	fs.BoolVar(&o.version, "v", false, "print the version and exit")
	fs.IntVar(&o.wait, "w", 4, "batch cmd: seconds to wait for the first response")
	fs.StringVar(&o.via, "via", "", "batch: reach <node> through this directly linked node")
	fs.BoolVar(&batchVerbose, "verbose", false, "batch: show progress and other traffic on stderr")
	fs.Var(&o.opts, "o", "config tokens as in gonje.cnf, in one quoted argument (repeatable); no config file needed")
	fs.Usage = func() {
		fmt.Fprint(stderr, `usage: gonje [-c|-f gonje.cnf] [-o key=value ...] [-split=true|false] [-log gonje.log] [-v]
       gonje [-f gonje.cnf] [-o "..."] [-via <link>] -c send <file> <node> <user>
       gonje [-f gonje.cnf] [-o "..."] [-via <link>] -w <secs> -c cmd <node> <command>
       gonje [-f gonje.cnf] [-o "..."] [-via <link>] -c msg <node> <user> <text>
-o local_node=ME local_port=1750 remote_host_name=PEER remote_host_addr=10.0.0.1
   applies gonje.cnf keys after the config file (which is then optional);
   quotes are optional (they only group several tokens)
batch mode is quiet: stdout = the result (cmd responses), stderr = errors;
   add -verbose to see progress and other traffic on stderr
batch exit codes: 0 done, 1 error, 3 interrupted (SIGINT/SIGTERM)
batch mode dials one link: <node> itself if it is a remote, else the
   -via <link>, else the via of a route=<node>,<link> or default_route
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	o.config = "gonje.cnf"
	switch *c {
	case "send", "cmd", "msg":
		o.mode, o.args = *c, fs.Args()
	case "":
	default:
		o.config, o.explicit = *c, true
	}
	if *f != "" {
		o.config, o.explicit = *f, true
	}
	if o.wait < 1 {
		return nil, fmt.Errorf("-w must be at least 1 second")
	}
	if o.mode == "" && len(fs.Args()) > 0 && !o.version {
		return nil, fmt.Errorf("unexpected arguments %q (batch mode is -c send|cmd|msg ...)", fs.Args())
	}
	if o.via != "" && o.mode == "" && !o.version {
		return nil, fmt.Errorf("-via is for batch mode (-c send|cmd|msg ...)")
	}
	return o, nil
}

// batchJob is one validated batch action.
type batchJob struct {
	mode  string
	node  string // the destination node (where the traffic is addressed)
	via   string // -via: the direct link to reach node through ("" = none)
	link  string // the one link dialled and watched (set by runBatch)
	user  string
	file  string
	text  string
	wait  time.Duration // cmd: wait this long for the first response
	quiet time.Duration // cmd: finish this long after the last response
	grace time.Duration // msg: wait after the NMR was written
	setup time.Duration // connect + signon timeout
	// cfgPath: the config file (to find a running interactive gonje
	// when our listener port is busy).
	cfgPath string
}

// newBatchJob checks the operands of a batch action:
//
//	send <file> <node> <user>
//	cmd  <node> <command text...>
//	msg  <node> <user> <text...>
func newBatchJob(o *cliOpts) (*batchJob, error) {
	j := &batchJob{mode: o.mode, via: o.via, wait: time.Duration(o.wait) * time.Second,
		quiet: time.Second, grace: time.Second, setup: 60 * time.Second}
	a := o.args
	switch o.mode {
	case "send":
		if len(a) != 3 {
			return nil, fmt.Errorf("usage: gonje -c send <file> <node> <user>")
		}
		j.file, j.node, j.user = a[0], a[1], a[2]
	case "cmd":
		if len(a) < 2 {
			return nil, fmt.Errorf("usage: gonje -c cmd <node> <command>")
		}
		j.node, j.text = a[0], strings.Join(a[1:], " ")
	case "msg":
		if len(a) < 3 {
			return nil, fmt.Errorf("usage: gonje -c msg <node> <user> <text>")
		}
		j.node, j.user, j.text = a[0], a[1], strings.Join(a[2:], " ")
	}
	j.node = strings.ToUpper(j.node)
	if j.via != "" {
		v, err := config.NodeName(j.via)
		if err != nil {
			return nil, fmt.Errorf("-via: %v", err)
		}
		if v == j.node {
			return nil, fmt.Errorf("-via %s: that is the destination node itself", v)
		}
		j.via = v
	}
	return j, nil
}

// batchRoute decides which single link a batch job dials to reach
// j.node, and returns the config the node is started with. Precedence:
//
//  1. -via <link>: an explicit route. A direct link to the destination
//     is dropped from the (batch-only) copy of the config, so the node's
//     own routing (direct link first) does not pick it instead.
//  2. the destination is a configured remote: a direct link.
//  3. route=<dest>,<via>[,<alt>]: its via (batch mode dials one link
//     only, so alt is not tried; name it with -via to use it).
//  4. default_route.
//
// The original cfg is never changed: the -via case works on a copy.
func batchRoute(j *batchJob, cfg *config.Config) (string, *config.Config, error) {
	if j.node == strings.ToUpper(cfg.LocalNode) {
		return "", nil, fmt.Errorf("%s is the local node", j.node)
	}
	if j.via != "" {
		if cfg.Remote(j.via) == nil {
			return "", nil, fmt.Errorf("-via %s: no remote node %s in the configuration (it must be a direct link)", j.via, j.via)
		}
		c := *cfg
		c.Remotes = nil
		for _, r := range cfg.Remotes {
			if r.Name != j.node {
				c.Remotes = append(c.Remotes, r)
			}
		}
		// Only the route this job needs: other routes may name the
		// dropped direct link, and batch mode uses none of them.
		c.Routes = []config.Route{{Dest: j.node, Via: j.via}}
		c.DefaultRoute = ""
		return j.via, &c, nil
	}
	if cfg.Remote(j.node) != nil {
		return j.node, cfg, nil
	}
	for _, rt := range cfg.Routes {
		if rt.Dest == j.node {
			return rt.Via, cfg, nil
		}
	}
	if cfg.DefaultRoute != "" {
		return cfg.DefaultRoute, cfg, nil
	}
	return "", nil, fmt.Errorf("no remote node or route for %s in the configuration (use -via <link>)", j.node)
}

// routeNote is " via LINK" when the job is routed, "" for a direct link.
func (j *batchJob) routeNote() string {
	if j.link == "" || j.link == j.node {
		return ""
	}
	return " via " + j.link
}

// batch runs one job: it dials the one remote (no listener, no UI),
// waits for signon, does the action, then closes WITHOUT signoff.
// Everything the operator should see goes to out (stderr) as plain
// lines; the log gets it too.
type batch struct {
	j      *batchJob
	n      *node.Node
	out    io.Writer
	log    *logx.Logger
	events <-chan link.Event
	up     bool      // signed on: from now on a lost link is fatal
	got    int       // command responses received from the node
	last   time.Time // when the last one arrived
	intr   <-chan os.Signal
	// interrupted: SIGINT/SIGTERM arrived; fail() then reports
	// "interrupted" and exits with exitInterrupted.
	interrupted bool
}

// Batch exit codes.
const (
	exitOK          = 0
	exitError       = 1
	exitInterrupted = 3
)

// batchSignals subscribes to the signals that interrupt a batch job (a
// variable so tests can send a fake signal).
var batchSignals = func() (<-chan os.Signal, func()) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGINT, syscall.SIGTERM)
	return c, func() { signal.Stop(c) }
}

// batchVerbose (-verbose) makes batch mode print its progress and any
// other incoming traffic on stderr. By default batch mode is quiet:
// stdout carries only the result (command responses) and stderr only
// errors, so a script gets exactly the answer. Everything is logged.
var batchVerbose bool

// say reports progress: always to the log, to stderr only with -verbose.
func (b *batch) say(s string) {
	if batchVerbose {
		fmt.Fprintln(b.out, "gonje: "+s)
	}
	b.log.Info("batch: " + s)
}

// fail reports the error that ends the job; it is always printed.
func (b *batch) fail(s string) int {
	msg := "error: " + s
	rc := exitError
	if b.interrupted {
		msg, rc = "interrupted", exitInterrupted
	}
	fmt.Fprintln(b.out, "gonje: "+msg)
	b.log.Info("batch: " + msg)
	return rc
}

// batchStdout receives the RESULT of a batch job: the text of each
// command response, one line per response line, so scripts can capture
// it (gonje -o ... -c cmd NODE ... > out.txt). Progress, errors and other
// inbound traffic stay on stderr. A variable so tests can capture it.
var batchStdout io.Writer = os.Stdout

// responseBody returns the message text of an inbound event (its
// link.Event.Shown text), without the header in front: z/VM RSCS's "From
// NODE: " / "From NODE (USER): " of the display text, or the log text's
// "from NODE[/USER] to USER: ".
func responseBody(text string) string {
	if strings.HasPrefix(text, "From ") || strings.HasPrefix(text, "from ") {
		if i := strings.Index(text, ": "); i >= 0 {
			return text[i+2:]
		}
	}
	return text
}

// show prints inbound traffic that arrives while connected: command
// responses from the target node to stdout (the result), everything
// else to stderr.
func (b *batch) show(ev link.Event) {
	switch ev.Kind {
	case link.EvMsgIn, link.EvRspIn, link.EvCmdIn:
		// ev.Node is the link the traffic came in on: for a routed job
		// the responses of the far node arrive over the via link (as do
		// the via node's own complaints, e.g. an unknown destination,
		// which are worth showing too).
		if ev.Kind == link.EvRspIn && ev.Node == b.j.link {
			fmt.Fprintln(batchStdout, responseBody(ev.Shown()))
		} else if batchVerbose {
			// e.g. NJE38's "Signon of link ... complete" notice
			fmt.Fprintf(b.out, "%s: %s\n", ev.Node, ev.Shown())
		}
		if ev.Node == b.j.link && ev.Kind == link.EvRspIn {
			// Only real responses count (the node classifies a message
			// addressed to us after our command as one); an unrelated
			// message is shown but does not end the wait. Counted here
			// so a fast response that arrives while we are still
			// waiting for the command to be written is not missed.
			b.got++
			b.last = time.Now()
		}
	case link.EvFileIn:
		b.say("received file " + ev.Text)
	case link.EvError:
		b.say(ev.Node + ": " + ev.Text)
	}
}

// waitEvent shows events until match returns done (or an error), the
// link goes down, or the timeout expires. tick runs every 20 ms and may
// also finish the wait.
func (b *batch) waitEvent(timeout time.Duration, match func(link.Event) (bool, error), tick func() bool) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case ev := <-b.events:
			b.show(ev)
			if b.up && ev.Kind == link.EvLink && ev.Node == b.j.link && strings.HasPrefix(ev.Text, "link down") {
				return fmt.Errorf("%s: %s", b.j.link, ev.Text)
			}
			if match != nil {
				if done, err := match(ev); done || err != nil {
					return err
				}
			}
		case <-t.C:
			if tick != nil && tick() {
				return nil
			}
		case <-deadline.C:
			return fmt.Errorf("timeout after %s", timeout)
		case <-b.intr:
			b.interrupted = true
			return fmt.Errorf("interrupted")
		}
	}
}

// stats returns the live session counters of the link.
func (b *batch) stats() link.Stats {
	for _, st := range b.n.Status() {
		if st.Name == b.j.link {
			return st.Stats
		}
	}
	return link.Stats{}
}

func runBatch(j *batchJob, cfg *config.Config, log *logx.Logger, out io.Writer, opts node.Options) int {
	b := &batch{j: j, out: out, log: log}
	intr, stop := batchSignals()
	defer stop()
	b.intr = intr
	// Batch mode dials exactly one link: the node itself, or the link a
	// route goes through; the traffic is still addressed to j.node and
	// the via node passes it on (store-and-forward).
	lk, rcfg, err := batchRoute(j, cfg)
	if err != nil {
		return b.fail(err.Error())
	}
	j.link, cfg = lk, rcfg
	// The general "timeout" shortens the signon window if it is smaller.
	if t := time.Duration(cfg.Timeout) * time.Second; t > 0 && t < j.setup {
		j.setup = t
	}
	// Some peers (HOUCICS) prefer to call us and, right after a session,
	// ignore or NAK our dial while they dial us. So batch mode also
	// listens (for the target node only) and keeps redialling every 2-5 s
	// within the signon window; whichever signs on first wins.
	opts.Log = log
	opts.OnlyRemote = j.link
	opts.PreferInbound = true
	if opts.RetryMin == 0 {
		opts.RetryMin, opts.RetryMax = 2*time.Second, 5*time.Second
	}
	if opts.StartJitter == 0 {
		opts.StartJitter = 10 * time.Millisecond
	}
	b.n = node.New(cfg, opts)
	id, events := b.n.Bus().Subscribe(4096)
	defer b.n.Bus().Unsubscribe(id)
	b.events = events
	defer b.n.Stop() // closes the link WITHOUT signoff
	if err := b.n.Listen(); err != nil {
		// The port is busy (usually the interactive gonje): dial only,
		// and say who holds the port.
		why := err.Error()
		if j.cfgPath != "" {
			why = instance.Diagnose(cfg, j.cfgPath, err)
		}
		b.say(fmt.Sprintf("cannot listen on %s:%d (%s); dialling only", cfg.LocalIP, cfg.LocalPort, why))
	}
	b.n.Start()
	err = b.waitEvent(j.setup, func(ev link.Event) (bool, error) {
		if ev.Kind == link.EvLink && ev.Node == j.link && strings.HasPrefix(ev.Text, "connect failed") {
			b.say(j.link + ": " + ev.Text) // progress; we keep trying
		}
		return ev.Kind == link.EvLink && ev.Node == j.link && strings.HasPrefix(ev.Text, "link up"), nil
	}, nil)
	if err != nil {
		return b.fail(fmt.Sprintf("connect: no signon with %s: %v", j.link, err))
	}
	b.up = true
	if j.link == j.node {
		b.say("connected to " + j.node)
	} else {
		b.say(fmt.Sprintf("connected to %s (route to %s)", j.link, j.node))
	}
	switch j.mode {
	case "send":
		return b.send()
	case "cmd":
		return b.cmd()
	}
	return b.msg()
}

func (b *batch) msg() int {
	before := b.stats().MsgsOut
	if err := b.n.SendMessage(b.j.node, b.j.user, b.j.text); err != nil {
		return b.fail(err.Error())
	}
	// Written to the socket once the session counted it, then a grace
	// period so the close does not cut it off.
	if err := b.waitEvent(30*time.Second, nil, func() bool { return b.stats().MsgsOut > before }); err != nil {
		return b.fail("message not sent: " + err.Error())
	}
	_ = b.waitEvent(b.j.grace, nil, nil) // keep showing inbound traffic
	// For a routed job "sent" means handed to the via node; NJE has no
	// end-to-end receipt for messages.
	b.say(fmt.Sprintf("message sent to %s/%s%s", b.j.node, strings.ToUpper(b.j.user), b.j.routeNote()))
	return 0
}

// responseCap bounds how long a cmd keeps reading once responses flow
// (a node that streams lines less than quiet apart would never go quiet).
const responseCap = 2 * time.Minute

// cmdDone decides when a batch cmd stops waiting. NJE has no "end of
// response" marker, so silence is the only signal:
//   - no response yet: give up wait after the command was sent;
//   - responses arrived: finish once quiet has passed since the last
//     one (the reply lines of one command come in a quick burst).
func cmdDone(got int, sent, last, now time.Time, wait, quiet time.Duration) bool {
	if got == 0 {
		return now.Sub(sent) >= wait
	}
	return now.Sub(last) >= quiet
}

func (b *batch) cmd() int {
	before := b.stats().CmdsOut
	b.got = 0
	if err := b.n.SendCommand(b.j.node, b.j.text); err != nil {
		return b.fail(err.Error())
	}
	if err := b.waitEvent(30*time.Second, nil, func() bool { return b.stats().CmdsOut > before }); err != nil {
		return b.fail("command not sent: " + err.Error())
	}
	b.say("command sent to " + b.j.node + b.j.routeNote() + ", waiting for responses")
	sent := time.Now()
	// The deadline is only a safety cap for a node that never stops
	// talking; the tick below normally ends the wait (see cmdDone).
	err := b.waitEvent(b.j.wait+responseCap, nil, func() bool {
		return cmdDone(b.got, sent, b.last, time.Now(), b.j.wait, b.j.quiet)
	})
	got := b.got
	if got == 0 {
		return b.fail(fmt.Sprintf("no response from %s within %s", b.j.node, b.j.wait))
	}
	if b.interrupted || (err != nil && !strings.HasPrefix(err.Error(), "timeout")) {
		return b.fail(err.Error())
	}
	b.say(fmt.Sprintf("%d response line(s) from %s", got, b.j.node))
	return 0
}

func (b *batch) send() int {
	f, err := b.n.SendFile(b.j.node, b.j.user, b.j.file)
	if err != nil {
		return b.fail(err.Error())
	}
	var size int64
	for _, r := range f.Records {
		size += int64(len(r))
	}
	// At least 60 s, plus time for big files (20 KB/s worst case).
	timeout := 60*time.Second + time.Duration(size/(20<<10))*time.Second
	unconfirmed := false
	err = b.waitEvent(timeout, func(ev link.Event) (bool, error) {
		if ev.Node != b.j.link { // file events name the link they use
			return false, nil
		}
		switch {
		case ev.Kind == link.EvFileOut && strings.Contains(ev.Text, f.Name+" delivered"):
			return true, nil
		case ev.Kind == link.EvFileOut && strings.Contains(ev.Text, f.Name+" sent to") &&
			strings.Contains(ev.Text, "did not confirm"):
			unconfirmed = true
			return true, nil
		case ev.Kind == link.EvError && strings.Contains(ev.Text, "file "+f.Name+" failed"):
			return true, fmt.Errorf("%s", ev.Text)
		case ev.Kind == link.EvStream && strings.Contains(ev.Text, "stays queued"):
			return true, fmt.Errorf("transfer refused by %s", b.j.link)
		}
		return false, nil
	}, nil)
	if err != nil {
		return b.fail(err.Error())
	}
	if unconfirmed {
		b.say(fmt.Sprintf("%s sent to %s/%s%s (peer did not confirm receipt)", f.Name, f.ToNode, f.ToUser, b.j.routeNote()))
		return 0
	}
	b.say(fmt.Sprintf("%s sent to %s/%s%s (%d records)", f.Name, f.ToNode, f.ToUser, b.j.routeNote(), len(f.Records)))
	return 0
}

// openLog opens the log file and records config warnings.
func openLog(path string, cfg *config.Config, cfgPath string) (*logx.Logger, error) {
	log, err := logx.Open(path, logx.ParseLevel(cfg.LogLevel))
	if err != nil {
		return nil, err
	}
	if cfgPath == "" {
		cfgPath = "(none, -o only)"
	}
	log.Info(fmt.Sprintf("gonje %s starting as %s, config %s", node.Version, cfg.LocalNode, cfgPath))
	for _, w := range cfg.Warnings {
		log.Warn(w)
	}
	for _, d := range []string{cfg.SendDir, cfg.RecvDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			log.Close()
			return nil, err
		}
	}
	return log, nil
}

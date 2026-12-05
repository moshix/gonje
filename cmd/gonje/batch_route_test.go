// Copyright 2026 by moshix

package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gonje/internal/config"
	"gonje/internal/logx"
	"gonje/internal/nje/link"
	"gonje/internal/node"
)

// TestViaFlag: -via is parsed for batch mode, refused without it, and
// checked against the destination by newBatchJob.
func TestViaFlag(t *testing.T) {
	o, err := parseArgs([]string{"-via", "houcics", "-c", "msg", "FAR", "U", "hi"}, io.Discard)
	if err != nil || o.via != "houcics" || o.mode != "msg" {
		t.Fatalf("%+v %v", o, err)
	}
	j, err := newBatchJob(o)
	if err != nil || j.via != "HOUCICS" || j.node != "FAR" {
		t.Fatalf("%+v %v", j, err)
	}
	if _, err := parseArgs([]string{"-via", "X"}, io.Discard); err == nil {
		t.Error("-via without batch mode accepted")
	}
	for _, via := range []string{"far", "TOOLONGNAME", "a/b"} {
		if _, err := newBatchJob(&cliOpts{mode: "msg", via: via, wait: 4, args: []string{"FAR", "U", "x"}}); err == nil {
			t.Errorf("-via %q accepted", via)
		}
	}
}

// TestBatchRoute: the link batch mode dials for each kind of
// destination, and that -via never changes the caller's config.
func TestBatchRoute(t *testing.T) {
	cfg := config.Defaults()
	cfg.LocalNode = "ME"
	cfg.Remotes = []*config.Remote{{Name: "B"}, {Name: "C"}, {Name: "D"}}
	cfg.Routes = []config.Route{{Dest: "X", Via: "C", Alt: "D"}, {Dest: "Y", Via: "C"}}
	mk := func(dest, via string) *batchJob {
		j, err := newBatchJob(&cliOpts{mode: "msg", via: via, wait: 4, args: []string{dest, "U", "x"}})
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	cases := []struct{ dest, via, want string }{
		{"B", "", "B"}, // direct link
		{"X", "", "C"}, // configured route: its via (alt is not dialled)
		{"Z", "B", "B"},
		{"B", "C", "C"}, // -via wins over a direct link
		{"X", "D", "D"}, // and over a configured route
	}
	for _, c := range cases {
		lk, rc, err := batchRoute(mk(c.dest, c.via), cfg)
		if err != nil || lk != c.want {
			t.Errorf("%s -via %q: link %q err %v, want %s", c.dest, c.via, lk, err, c.want)
			continue
		}
		if c.via == "" && rc != cfg {
			t.Errorf("%s: config copied without -via", c.dest)
		}
		if c.via != "" {
			// The copy routes dest via the link and has no direct link to
			// dest, so the node's routing cannot bypass -via.
			if rc.Remote(c.dest) != nil || len(rc.Routes) != 1 || rc.Routes[0] != (config.Route{Dest: c.dest, Via: c.via}) {
				t.Errorf("%s -via %s: config %+v", c.dest, c.via, rc)
			}
		}
	}
	if len(cfg.Remotes) != 3 || len(cfg.Routes) != 2 {
		t.Fatalf("caller's config changed: %+v", cfg)
	}
	// No route: an error, unless there is a default route.
	if _, _, err := batchRoute(mk("Z", ""), cfg); err == nil || !strings.Contains(err.Error(), "-via") {
		t.Errorf("no route: %v", err)
	}
	cfg.DefaultRoute = "D"
	if lk, _, err := batchRoute(mk("Z", ""), cfg); err != nil || lk != "D" {
		t.Errorf("default route: %q %v", lk, err)
	}
	// -via must be a configured remote; the local node is no destination.
	for _, j := range []*batchJob{mk("Z", "NOPE"), mk("ME", ""), mk("me", "B")} {
		if _, _, err := batchRoute(j, cfg); err == nil {
			t.Errorf("%+v accepted", j)
		}
	}
}

// relay starts in-process nodes NODEB and NODEC, linked to each other;
// NODEB also accepts NODEA (the batch job). It returns NODEB's address
// and the event streams of both, once the B-C link is up.
func relay(t *testing.T) (bAddr string, bev, cev <-chan link.Event, cRecv string) {
	t.Helper()
	start := func(name string, remotes []*config.Remote, user string) (*node.Node, string, <-chan link.Event) {
		cfg := config.Defaults()
		dir := t.TempDir()
		cfg.LocalNode, cfg.LocalIP, cfg.LocalPort = name, "127.0.0.1", 0
		cfg.SendDir, cfg.RecvDir = filepath.Join(dir, "out"), filepath.Join(dir, "in")
		cfg.Remotes = remotes
		n := node.New(cfg, node.Options{User: user, Handshake: 3 * time.Second})
		if err := n.Listen(); err != nil {
			t.Fatal(err)
		}
		_, ev := n.Bus().Subscribe(10000)
		return n, cfg.RecvDir, ev
	}
	// NODEC only accepts (port 1: its own dials fail); NODEB dials it.
	c, recv, cev := start("NODEC", []*config.Remote{{Name: "NODEB", Port: 1, Keepalive: 5}}, "CAROL")
	c.Start()
	t.Cleanup(c.Stop)
	cport := c.Addr().String()[strings.LastIndex(c.Addr().String(), ":")+1:]
	p, _ := strconv.Atoi(cport)
	b, _, bev := start("NODEB", []*config.Remote{
		{Name: "NODEA", Port: 1, Keepalive: 5},
		{Name: "NODEC", Addr: "127.0.0.1", Port: p, Keepalive: 5},
	}, "BOB")
	b.Start()
	t.Cleanup(b.Stop)
	deadline := time.After(15 * time.Second)
	for {
		select {
		case e := <-bev:
			if e.Kind == link.EvLink && e.Node == "NODEC" && strings.HasPrefix(e.Text, "link up") {
				return b.Addr().String(), bev, cev, recv
			}
		case <-deadline:
			t.Fatal("NODEB-NODEC link never came up")
		}
	}
}

// TestBatchViaRoute: batch NODEA dials only NODEB and reaches NODEC
// behind it, with -via and with a configured route: a message and a
// file arrive at NODEC, and NODEC's command responses come back.
func TestBatchViaRoute(t *testing.T) {
	batchVerbose = true
	defer func() { batchVerbose = false }()
	bAddr, _, cev, cRecv := relay(t)
	opts := node.Options{User: "ALICE", Handshake: 3 * time.Second}
	var out, res bytes.Buffer
	batchStdout = &res
	defer func() { batchStdout = os.Stdout }()

	// -via: msg to a node that is not in the configuration at all.
	cfg := batchCfg(t, bAddr)
	j := job("msg", "NODEC", "CAROL", "hello", "over", "there")
	j.via = "NODEB"
	if rc := runBatch(j, cfg, logx.Discard(), &out, opts); rc != 0 {
		t.Fatalf("msg rc %d:\n%s", rc, out.String())
	}
	waitFor(t, cev, link.EvMsgIn, "hello over there")
	if !strings.Contains(out.String(), "gonje: connected to NODEB (route to NODEC)") ||
		!strings.Contains(out.String(), "gonje: message sent to NODEC/CAROL via NODEB") {
		t.Fatalf("msg output:\n%s", out.String())
	}

	// Configured route (as -o route=NODEC,NODEB gives): cmd, answered by
	// NODEC (its Q SYS lists its one link, NODEB).
	cfg.Routes = []config.Route{{Dest: "NODEC", Via: "NODEB"}}
	out.Reset()
	if rc := runBatch(job("cmd", "NODEC", "Q", "SYS"), cfg, logx.Discard(), &out, opts); rc != 0 {
		t.Fatalf("cmd rc %d:\n%s", rc, out.String())
	}
	if !strings.Contains(res.String(), "link found") ||
		!strings.Contains(out.String(), "command sent to NODEC via NODEB") {
		t.Fatalf("cmd stdout:\n%s\nstderr:\n%s", res.String(), out.String())
	}

	// send with -via: NODEB takes it, NODEC ends up with it.
	f := filepath.Join(t.TempDir(), "routed.txt")
	os.WriteFile(f, []byte("line one\nline two\n"), 0o644)
	out.Reset()
	sj := job("send", f, "NODEC", "CAROL")
	sj.via = "NODEB"
	if rc := runBatch(sj, cfg, logx.Discard(), &out, opts); rc != 0 {
		t.Fatalf("send rc %d:\n%s", rc, out.String())
	}
	if !strings.Contains(out.String(), "sent to NODEC/CAROL via NODEB") {
		t.Fatalf("send output:\n%s", out.String())
	}
	waitFor(t, cev, link.EvFileIn, "ROUTED")
	got, _ := filepath.Glob(filepath.Join(cRecv, "*"))
	if len(got) == 0 {
		t.Fatal("NODEC saved no file")
	}
}

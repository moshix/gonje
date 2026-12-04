// Copyright 2026 by moshix

package node

import (
	"strings"
	"testing"
	"time"

	"gonje/internal/config"
	"gonje/internal/ebcdic"
	"gonje/internal/nje/records"
)

// answerTestNode is NODEB (user BOB) with one link, NODEA (dials out,
// never connected), a route to NODEC via NODEA and a default route; not
// started.
func answerTestNode() *Node {
	cfg := config.Defaults()
	cfg.LocalNode = "NODEB"
	cfg.Remotes = []*config.Remote{{Name: "NODEA", Addr: "10.1.2.3", Port: 175}}
	cfg.Routes = []config.Route{{Dest: "NODEC", Via: "NODEA", Alt: "NODEX"}}
	cfg.DefaultRoute = "NODEA"
	return New(cfg, Options{User: "BOB"})
}

// TestAnswerIBMFormats: every answer in z/VM RSCS / CP's wording, no line
// naming our node, none wider than 63, never an address.
func TestAnswerIBMFormats(t *testing.T) {
	n := answerTestNode()
	defer func(f func() time.Time) { answerNow = f }(answerNow)
	answerNow = func() time.Time { return time.Date(2026, 12, 4, 15, 4, 5, 0, time.UTC) }
	linksHdr := "Link                         Line|Name     Status     Type     Addr LU Name  Logmode  Queueing"
	nodesHdr := "Node                                                  Alternate|" +
		"Name     --------------- Primary Links -------------- Link"
	rowA := "NODEA    NODEA    ...      ...      ...      ...      ..."
	rowC := "NODEC    NODEA    ...      ...      ...      ...      NODEX"
	cases := []struct{ cmd, want string }{
		// CP's queries behind "CPQ: " (DMT172I).
		{"CPQ N", "CPQ: BOB      - DSC"},
		{"cpquery names", "CPQ: BOB      - DSC"},
		{"CP Q USERS", "CPQ:      1 USERS,      0 DIALED,      0 NET"},
		{"CPQ U BOB", "CPQ: BOB - DSC"},
		{"CPQ U ALICE", "CPQ: ALICE not logged on"},
		// The weekday is the real one, upper case (not the word MONDAY).
		{"CPQ TIME", "CPQ: TIME IS 15:04:05 UTC FRIDAY 12/04/26"},
		{"Q T", "CPQ: TIME IS 15:04:05 UTC FRIDAY 12/04/26"},
		{"CPQ LOG", "CPQ: There is no logmsg data"},
		{"CPQ", "Invalid command CPQ"},
		{"CPQ LINKS", "Invalid keyword LINKS"},
		// RSCS's queries.
		{"Q", "Invalid command Q"},
		{"Q SYS", linksHdr + "|NODEA    active     TCPNJE   ...  ...      ...      fifo|1 link found"},
		{"Q S L", linksHdr + "|NODEA    active     TCPNJE   ...  ...      ...      fifo|1 link found"},
		{"Q LINK", linksHdr + "|NODEA    active     TCPNJE   ...  ...      ...      fifo|1 link found"},
		{"Q S L CONN", "0 links found"},
		{"Q LINKS CONNECT", "0 links found"},
		{"Q LINKS CONN", "0 links found"},
		{"Q LINK CONN", "0 links found"},
		{"Q S A", "0 links found"},
		{"Q S NODE", nodesHdr + "|" + rowA + "|" + rowC + "|2 nodes found"},
		{"Q NODEA", linksHdr + "|NODEA    active     TCPNJE   ...  ...      ...      fifo"},
		{"Q NODEC", nodesHdr + "|" + rowC},
		{"Q NODEC PATH", nodesHdr + "|" + rowC},
		{"Q NODE NODEC PATH", nodesHdr + "|" + rowC},
		{"Q NODEB", "NODEB is the local node"},
		{"Q NODE NODEB", "NODEB is the local node"},
		{"Q NODEZ", "Location NODEZ is not defined"},
		{"Q NODE", "Invalid keyword NODE"},
		{"Q S BOGUS", "Invalid keyword BOGUS"},
		{"Q NOT-A-NODE", "Invalid keyword NOT-A-NODE"},
		{"SHUTDOWN NOW", "Invalid command SHUTDOWN"},
	}
	for _, c := range cases {
		m, err := records.NewCommand("NODEA", "ALICE", "NODEB", c.cmd)
		if err != nil {
			t.Fatal(err)
		}
		got := n.answer(m)
		if strings.Join(got, "|") != c.want {
			t.Errorf("%q:\n got %q\nwant %q", c.cmd, strings.Join(got, "|"), c.want)
		}
		for _, l := range got {
			if len(l) > answerWidth || strings.HasPrefix(l, "NODEB: ") || strings.Contains(l, "10.1.2.3") ||
				strings.Contains(l, "175") {
				t.Errorf("%q: bad line %q", c.cmd, l)
			}
		}
	}
	if l := n.answerCommand("  "); len(l) != 1 || l[0] != "Invalid command" {
		t.Fatalf("empty %q", l)
	}
	if l := n.answer(&records.NMR{Flag: 0xA0, Type: records.NMRTypeFormatted, Msg: []byte{1}}); len(l) != 1 ||
		l[0] != "Formatted commands are not supported" {
		t.Fatalf("formatted %q", l)
	}
}

// TestAnswerCPLevel: CPQ CPLEVEL is gonje's version and its start time.
func TestAnswerCPLevel(t *testing.T) {
	n := answerTestNode()
	m, _ := records.NewCommand("NODEA", "ALICE", "NODEB", "CPQ CPLEVEL")
	l := n.answer(m)
	if len(l) != 2 || l[0] != "CPQ: GONJE VERSION "+strings.ToUpper(Version) || !strings.HasPrefix(l[1], "CPQ: IPL AT ") {
		t.Fatalf("%q", l)
	}
}

// TestRSCSFormatters: status words, count lines, empty tables and the
// verbatim column headers.
func TestRSCSFormatters(t *testing.T) {
	for _, c := range []struct {
		l    LinkStatus
		want string
	}{
		{LinkStatus{State: Up}, "connect"},
		{LinkStatus{State: Draining, Held: true}, "connect"},
		{LinkStatus{State: Down, Held: true, Addr: "h:1"}, "inactive"},
		{LinkStatus{State: Down, Held: true}, "active"}, // accept-only still takes calls
		{LinkStatus{State: Down, Addr: "h:1"}, "active"},
		{LinkStatus{State: Connecting, Addr: "h:1"}, "active"},
	} {
		if got := fmtLinkStatus(c.l); got != c.want {
			t.Errorf("%+v: %s, want %s", c.l, got, c.want)
		}
	}
	if fmtFound(1, "link") != "1 link found" || fmtFound(3, "node") != "3 nodes found" || fmtFound(0, "link") != "0 links found" {
		t.Fatal("count lines")
	}
	if l := fmtLinksTable(0, nil); len(l) != 1 || l[0] != "No link defined" {
		t.Fatalf("%q", l)
	}
	if l := fmtNodesTable(nil); len(l) != 1 || l[0] != "No node defined" {
		t.Fatalf("%q", l)
	}
	lh, nh := fmtLinksHeader(), fmtNodesHeader()
	if strings.Index(lh[0], "Line") != 29 || strings.Index(lh[1], "Addr") != 29 {
		t.Fatalf("links header %q", lh)
	}
	if len(nh[0]) != answerWidth || strings.Index(nh[0], "Alternate") != 54 || strings.LastIndex(nh[1], "Link") != 54 {
		t.Fatalf("nodes header %q", nh)
	}
}

// TestRSCSDisplay: received messages and responses are shown as z/VM RSCS
// shows them (DMT170I / DMT171I), an older peer's "<node>: " in front of
// an answer is dropped, a person's text is never changed.
func TestRSCSDisplay(t *testing.T) {
	n := answerTestNode()
	msg := func(fromUser, toUser, text string) *records.NMR {
		return records.NewMessages("NODEA", fromUser, "NODEB", toUser, text)[0]
	}
	req := &records.NMR{Flag: 0xA0, FromNode: "NODEB"}
	copy(req.Out[:], ebcdic.Field("BOB", 8))
	rsp := func(text string) *records.NMR { return records.NewResponse(req, "NODEA", text) }
	cases := []struct {
		m    *records.NMR
		want string
	}{
		{msg("ALICE", "BOB", "hello"), "From NODEA (ALICE): hello"},
		{msg("ALICE", "bob", "hello"), "From NODEA (ALICE): hello"},
		{msg("ALICE", "BOB", "NODEA: hi"), "From NODEA (ALICE): NODEA: hi"},
		{msg("ALICE", "MAINT", "hello"), "From NODEA (ALICE) to MAINT: hello"},
		// A reply from user "*" (3270BBS / gonje replyTo) is from the node.
		{msg("*", "BOB", "NODEA: BOB not logged on"), "From NODEA: BOB not logged on"},
		{rsp("1 link found"), "From NODEA: 1 link found"},
		{rsp("NODEA: gonje 0.9 NJE node"), "From NODEA: gonje 0.9 NJE node"},
		{rsp("NODEAX: x"), "From NODEA: NODEAX: x"},
		{rsp("CPQ: TIME IS 10:00:00"), "From NODEA: CPQ: TIME IS 10:00:00"},
	}
	for _, c := range cases {
		if got := n.rscsDisplay(c.m, clean(c.m.Text())); got != c.want {
			t.Errorf("%q: got %q, want %q", c.m.Text(), got, c.want)
		}
	}
}

// TestAnswerEchoAndWidth: an error answer repeats at most 16 printable
// ASCII characters of the remote's word, and the 63-column cut never
// splits a rune.
func TestAnswerEchoAndWidth(t *testing.T) {
	n := answerTestNode()
	if l := n.answerCommand("ABCDEFGHIJKLMNOPQRSTUVWXYZ"); len(l) != 1 || l[0] != "Invalid command ABCDEFGHIJKLMNOP" {
		t.Fatalf("long verb %q", l)
	}
	if l := n.answerCommand("Q S X\x1b[2J\u00e9"); len(l) != 1 || l[0] != "Invalid keyword X.[2J." {
		t.Fatalf("control characters %q", l)
	}
	if l := n.answerCommand("\u00a2\u00ac"); len(l) != 1 || l[0] != "Invalid command .." {
		t.Fatalf("non-ASCII verb %q", l)
	}
	long := strings.Repeat("\u00e9", 70)
	if got := cutColumns(long, answerWidth); got != strings.Repeat("\u00e9", answerWidth) {
		t.Fatalf("cut %d runes", len([]rune(got)))
	}
	if got := cutColumns("short", answerWidth); got != "short" {
		t.Fatalf("%q", got)
	}
}

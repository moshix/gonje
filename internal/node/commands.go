// Copyright 2026 by moshix

package node

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"gonje/internal/nje/records"
)

// --- IBM answer format -------------------------------------------------------
//
// Inbound commands are answered as z/VM RSCS and CP answer them. Sources
// (z/VM 7.4 editions, pages as printed): RSCS Networking Operation and
// Use SC24-6319-74 ("OU"), RSCS Networking Messages and Codes
// GC24-6318-74 ("MC"), CP Commands and Utilities Reference SC24-6268-74
// ("CP").
//   - No line names the answering node: the receiving side puts "From
//     NODE: " in front (MC p.35, DMT170I; gonje's own display of what it
//     receives is rscsFrom in node.go).
//   - No message numbers: RSCS issues its QUERY answers as with CP SET
//     EMSG TEXT, and columnar answers carry none (MC p.1). Errors keep
//     only their text too ("Invalid command X").
//   - CPQUERY answers are CP's own responses with "CPQ: " in front (MC
//     p.35, DMT172I; OU pp.144-145).
//   - Every line is at most answerWidth (63) columns.
//   - Keywords may be abbreviated to the minimum IBM's syntax diagrams
//     print in capitals (abbrev): Q S L CONN is QUERY SYSTEM LINKS
//     CONNECT.
//   - Never an IP address, a host name or a port.
// Q FILES is gonje's own (counts only); RSCS's QUERY FILES lists files.

// maxResponseLine is the NMR text limit for one response line.
const maxResponseLine = records.NMRMaxText

// answerWidth is the widest answer line: "RSCS can only use 63 of the 80
// characters to display a columnar message", as a remote message gets the
// source node and user in front (MC p.213; p.207: remote messages up to 63
// with MSGNOH).
const answerWidth = 63

// answerNow is the clock of CPQ TIME (a seam for tests).
var answerNow = time.Now

// abbrev reports whether w is name abbreviated to at least min characters:
// in IBM's syntax diagrams the capital letters of a keyword are its minimum
// ("Query System Links": Q S L is QUERY SYSTEM LINKS).
func abbrev(w, name string, min int) bool {
	return len(w) >= min && len(w) <= len(name) && name[:len(w)] == w
}

// cmdKeyword is one keyword of a syntax diagram: its full spelling and the
// length of its minimum abbreviation.
type cmdKeyword struct {
	name string
	min  int
}

// keywordOf returns the full spelling of w among kws, "" for none. Within
// one list no abbreviation fits two keywords.
func keywordOf(w string, kws []cmdKeyword) string {
	for _, k := range kws {
		if abbrev(w, k.name, k.min) {
			return k.name
		}
	}
	return ""
}

// cpqOperands are the CPQUERY operands answered (OU p.144: CPLEVEL,
// LOGmsg, Names, Time, Users [userid]). CPUid, Files and INDicate are not:
// there is no processor, CP spool or CP load behind gonje to report.
var cpqOperands = []cmdKeyword{{"CPLEVEL", 7}, {"LOGMSG", 3}, {"NAMES", 1}, {"TIME", 1}, {"USERS", 1}}

// rscsQOperands are the RSCS QUERY operands answered (OU p.187: Files,
// LINKs, NODE, System; any other name is a nodeid).
var rscsQOperands = []cmdKeyword{{"FILES", 1}, {"LINKS", 4}, {"NODE", 4}, {"SYSTEM", 1}}

// sysOperands are the QUERY SYSTEM operands answered (OU p.214: Active,
// Links, NODEs).
var sysOperands = []cmdKeyword{{"ACTIVE", 1}, {"LINKS", 1}, {"NODES", 4}}

// connectFilter is the CONNect filter of QUERY LINKS and QUERY SYSTEM
// LINKS (OU pp.199, 229); pathOption QUERY [NODE] nodeid's PATH (OU
// pp.206-207).
var (
	connectFilter = cmdKeyword{"CONNECT", 4}
	pathOption    = cmdKeyword{"PATH", 4}
)

// isQueryKeyword reports whether w, as the first operand of a query, is a
// keyword (abbreviations included) rather than a nodeid. Keywords always
// win: "Q S" is QUERY SYSTEM even if a node S is defined; such a node is
// reached as Q NODE S.
func isQueryKeyword(w string) bool {
	return keywordOf(w, cpqOperands) != "" || keywordOf(w, rscsQOperands) != ""
}

// validName reports whether s can be a node or user ID: 1-8 of A-Z, 0-9,
// @, # and $ (upper case: commands are matched in upper case).
func validName(s string) bool {
	if len(s) < 1 || len(s) > 8 {
		return false
	}
	for _, r := range s {
		if !((r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '@' || r == '#' || r == '$') {
			return false
		}
	}
	return true
}

// canonQuery returns a query's operands with every keyword spelled out in
// full (CPQUERY: cp true, only its own operands), names left as typed.
func canonQuery(args []string, cp bool) []string {
	a := append([]string(nil), args...)
	if len(a) == 0 {
		return a
	}
	if k := keywordOf(a[0], cpqOperands); k != "" {
		a[0] = k // USERS userid: the name stays as typed
		return a
	}
	if cp {
		return a
	}
	k := keywordOf(a[0], rscsQOperands)
	switch k {
	case "":
		// Q nodeid [PATH]
		if len(a) == 2 && abbrev(a[1], pathOption.name, pathOption.min) {
			a[1] = pathOption.name
		}
		return a
	case "SYSTEM":
		if len(a) > 1 {
			if s := keywordOf(a[1], sysOperands); s != "" {
				a[1] = s
			}
		}
		if len(a) > 2 && a[1] == "LINKS" && abbrev(a[2], connectFilter.name, connectFilter.min) {
			a[2] = connectFilter.name
		}
	case "LINKS":
		if len(a) > 1 && abbrev(a[1], connectFilter.name, connectFilter.min) {
			a[1] = connectFilter.name
		}
	case "NODE":
		if len(a) > 2 && abbrev(a[2], pathOption.name, pathOption.min) {
			a[2] = pathOption.name
		}
	}
	a[0] = k
	return a
}

// wordsAre reports whether w is exactly the words want.
func wordsAre(w []string, want ...string) bool {
	if len(w) != len(want) {
		return false
	}
	for i := range w {
		if w[i] != want[i] {
			return false
		}
	}
	return true
}

// echoMax is the most characters of a remote's word an error answer
// repeats.
const echoMax = 16

// echoWord is a word of the remote's command as an error answer repeats
// it: anything that is not printable ASCII becomes '.' (the text came from
// another node and goes back into an NMR and onto its operator's screen)
// and it is cut to echoMax characters.
func echoWord(w string) string {
	r := []rune(strings.Map(func(c rune) rune {
		if c < 0x20 || c > 0x7E {
			return '.'
		}
		return c
	}, w))
	if len(r) > echoMax {
		r = r[:echoMax]
	}
	return string(r)
}

// fmtInvalidCommand is RSCS's DMT201E "Invalid command command" (MC p.42),
// the answer to a verb gonje does not know (no command at all: "Invalid
// command", without a trailing blank).
func fmtInvalidCommand(cmd string) string {
	return strings.TrimSpace("Invalid command " + echoWord(cmd))
}

// fmtInvalidKeyword is RSCS's DMT204E "Invalid keyword keyword" (MC p.42),
// the answer to a known verb with operands it does not take.
func fmtInvalidKeyword(kw string) string { return "Invalid keyword " + echoWord(kw) }

// badQueryWord picks the word an "Invalid keyword" answer to a query names:
// the first operand that is no keyword and not in a name slot (the first
// operand of QUERY, a nodeid; the one after USERS or NODE), else the last
// operand.
func badQueryWord(args []string, cp bool) string {
	for i, w := range args {
		known := isQueryKeyword(w) || keywordOf(w, sysOperands) != "" ||
			abbrev(w, connectFilter.name, connectFilter.min) || abbrev(w, pathOption.name, pathOption.min)
		if cp {
			known = keywordOf(w, cpqOperands) != ""
		}
		nameSlot := validName(w) && ((i == 0 && !cp) ||
			(i > 0 && (keywordOf(args[i-1], cpqOperands) == "USERS" || (!cp && args[i-1] == "NODE"))))
		if !known && !nameSlot {
			return w
		}
	}
	return args[len(args)-1]
}

// answer builds the response lines for an inbound command NMR (see "IBM
// answer format" above). Nothing a remote sends is ever executed.
func (n *Node) answer(m *records.NMR) []string {
	var lines []string
	if m.IsFormatted() {
		// RSCS has no message for this (it accepts formatted commands):
		// short plain text, no node name.
		lines = []string{"Formatted commands are not supported"}
	} else {
		lines = n.answerCommand(strings.TrimSpace(m.Text()))
	}
	for i, l := range lines {
		lines[i] = cutColumns(l, answerWidth)
	}
	return lines
}

// cutColumns cuts l to at most width characters, on a rune boundary (a
// node or file name from the configuration may hold non-ASCII text).
func cutColumns(l string, width int) string {
	if len(l) <= width {
		return l // bytes >= runes: nothing to cut
	}
	if r := []rune(l); len(r) > width {
		return string(r[:width])
	}
	return l
}

// topo is one snapshot of the node's links and routes, read once per
// answer, so every part of an answer describes the same node.
type topo struct {
	links  []LinkStatus
	routes []RouteStatus
}

// answerCommand answers one command text. Words are compared in upper
// case. Verbs:
//   - QUERY (Q, QU, ...; OU p.186): RSCS's queries, and CP's (below);
//   - CPQUERY (CPQ, ...; OU p.144) and CP QUERY (CP Q): CP's queries,
//     answered with "CPQ: " (DMT172I). RSCS's CP command is not for
//     general users (OU p.142), so CP Q is taken as CPQUERY.
//
// The plain QUERY verb also takes CPQUERY's operands (Q NAMES, Q TIME),
// which RSCS itself would refuse: they are answered exactly like CPQUERY.
func (n *Node) answerCommand(text string) []string {
	w := strings.Fields(strings.ToUpper(text))
	if len(w) == 0 {
		return []string{fmtInvalidCommand("")}
	}
	// The links and routes, read at most once and only when an answer
	// needs them.
	snap := sync.OnceValue(func() topo { return topo{links: n.Status(), routes: n.Routes()} })
	switch {
	case len(w) >= 2 && w[0] == "CP" && abbrev(w[1], "QUERY", 1):
		return n.answerQuery(snap, w[0]+" "+w[1], w[2:], true)
	case abbrev(w[0], "CPQUERY", 3):
		return n.answerQuery(snap, w[0], w[1:], true)
	case abbrev(w[0], "QUERY", 1):
		return n.answerQuery(snap, w[0], w[1:], false)
	}
	return []string{fmtInvalidCommand(w[0])}
}

// answerQuery answers QUERY (cp false) and CPQUERY / CP QUERY (cp true)
// with the operands args; verb is the verb as typed.
func (n *Node) answerQuery(snap func() topo, verb string, args []string, cp bool) []string {
	a := canonQuery(args, cp)
	local := n.localName()
	switch {
	case len(a) == 0:
		return []string{fmtInvalidCommand(verb)}
	// CP's queries, for both verbs: CP's responses behind "CPQ: ".
	case wordsAre(a, "NAMES"):
		return cpq([]string{fmtNameRow(n.opts.User)})
	case wordsAre(a, "USERS"):
		return cpq([]string{fmtCPUsers(1)})
	case len(a) == 2 && a[0] == "USERS" && validName(a[1]):
		return cpq([]string{fmtCPUser(a[1], n.opts.User)})
	case wordsAre(a, "TIME"):
		return cpq([]string{fmtTime(answerNow())})
	case wordsAre(a, "CPLEVEL"):
		return cpq(fmtCPLevel(n.start))
	case wordsAre(a, "LOGMSG"):
		// gonje has no log message: CP's answer without one (CP p.997).
		return cpq([]string{"There is no logmsg data"})
	case cp:
		return []string{fmtInvalidKeyword(badQueryWord(args, cp))}
	// RSCS's queries. QUERY SYSTEM alone is QUERY SYSTEM LINKS (OU p.214).
	case wordsAre(a, "SYSTEM"), wordsAre(a, "SYSTEM", "LINKS"), wordsAre(a, "LINKS"):
		t := snap()
		return fmtLinksTable(len(t.links), linksWhere(t.links, nil))
	case wordsAre(a, "SYSTEM", "LINKS", "CONNECT"), wordsAre(a, "LINKS", "CONNECT"),
		wordsAre(a, "SYSTEM", "ACTIVE"):
		t := snap()
		return fmtLinksTable(len(t.links), linksWhere(t.links, linkConnected))
	case wordsAre(a, "SYSTEM", "NODES"):
		return fmtNodesTable(knownNodesOf(local, snap()))
	case wordsAre(a, "FILES"):
		return n.queryFiles(snap().links)
	case len(a) == 2 && a[0] == "NODE" && validName(a[1]),
		len(a) == 3 && a[0] == "NODE" && a[2] == "PATH" && validName(a[1]):
		return answerNodeRoute(local, snap(), a[1])
	case len(a) == 1 && !isQueryKeyword(a[0]) && validName(a[0]):
		return answerQueryID(local, snap(), a[0])
	case len(a) == 2 && a[1] == "PATH" && !isQueryKeyword(a[0]) && validName(a[0]):
		return answerNodeRoute(local, snap(), a[0])
	}
	return []string{fmtInvalidKeyword(badQueryWord(args, cp))}
}

// --- CP's queries ------------------------------------------------------------

// cpq puts DMT172I's "CPQ: " in front of every CP response line (MC p.35).
func cpq(lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = "CPQ: " + l
	}
	return out
}

// cpDevice is what CP QUERY NAMES / USERS userid show where CP shows the
// user's terminal device: gonje's user (Options.User, the ID it sends as)
// has no terminal CP would know, so it reads as CP's DSC (disconnected).
const cpDevice = "DSC"

// fmtNameRow is one CP QUERY NAMES cell (CP pp.1037-1038): "userid   -
// rdev", the user ID padded to 8. gonje's only user is its own.
func fmtNameRow(user string) string {
	return strings.TrimRight(fmt.Sprintf("%-8s - %-4s", strings.ToUpper(user), cpDevice), " ")
}

// fmtCPUsers is CP QUERY USERS (CP p.1282): "nnnnnn USERS, mmmmmm DIALED,
// xxxxxx NET", each count six wide.
func fmtCPUsers(users int) string {
	return fmt.Sprintf("%6d USERS, %6d DIALED, %6d NET", users, 0, 0)
}

// fmtCPUser is CP QUERY USERS userid (CP pp.1282-1283): "userid - rdev"
// for gonje's own user, else HCP045E "userid not logged on", which CP also
// gives for a user ID that does not exist, so a remote node cannot probe
// for accounts.
func fmtCPUser(user, own string) string {
	if strings.EqualFold(user, own) {
		return strings.ToUpper(user) + " - " + cpDevice
	}
	return fmtNotLoggedOn(user)
}

// fmtNotLoggedOn is RSCS's DMT331E "userid not logged on" (MC p.55), CP's
// HCP045E wording too.
func fmtNotLoggedOn(user string) string { return strings.ToUpper(user) + " not logged on" }

// fmtTime is CP QUERY TIME's first line (CP p.1237, SHORTDATE): "TIME IS
// hh:mm:ss zone weekday mm/dd/yy". Its second line (CONNECT=, VIRTCPU=,
// TOTCPU=: the asking virtual machine's session) has nothing to report
// here and is left out.
func fmtTime(now time.Time) string {
	// "MONDAY" is no Go layout token (only "Monday" is): format, then
	// upper-case.
	return "TIME IS " + strings.ToUpper(now.Format("15:04:05 MST Monday 01/02/06"))
}

// fmtCPLevel is CP QUERY CPLEVEL (CP p.837): the version line ("z/VM
// VERSION v RELEASE r.m, ..." on VM, gonje's version here) and "IPL AT
// mm/dd/yy hh:mm:ss zone", when the node started. CP's "GENERATED AT"
// line is left out: gonje does not know when it was built.
func fmtCPLevel(ipl time.Time) []string {
	return []string{"GONJE VERSION " + strings.ToUpper(Version),
		"IPL AT " + strings.ToUpper(ipl.Format("01/02/06 15:04:05 MST"))}
}

// --- RSCS queries: QUERY SYSTEM [LINKS [CONNECT] | ACTIVE | NODES],
// QUERY LINKS [CONNECT], QUERY nodeid [PATH], QUERY NODE nodeid [PATH].
// Each answer is a SELECTION from one topo snapshot (linksWhere,
// knownNodesOf, findNode) laid out by small FORMATTERS (fmt*) as z/VM
// RSCS does: columns one blank apart, values padded to the column width,
// an empty value "...", header words two columns share on an upper header
// line (OU p.187 usage note 2).

// linkConnected is the CONNect filter and QUERY SYSTEM ACTIVE's: the link
// is signed on (Up, or Draining: signed on, finishing transfers before
// signoff), RSCS status "connect". RSCS counts "connect", "intreq" and
// "released" links as active (OU p.215); gonje has only the first, so
// ACTIVE and LINKS CONNECT select the same links.
func linkConnected(l LinkStatus) bool { return l.State == Up || l.State == Draining }

// linksWhere selects the links keep accepts (nil keep: all), in
// configuration order.
func linksWhere(links []LinkStatus, keep func(LinkStatus) bool) []LinkStatus {
	var out []LinkStatus
	for _, l := range links {
		if keep == nil || keep(l) {
			out = append(out, l)
		}
	}
	return out
}

// fmtFound is RSCS's count line under a table: "1 link found", "3 links
// found".
func fmtFound(count int, what string) string {
	if count == 1 {
		return fmt.Sprintf("1 %s found", what)
	}
	return fmt.Sprintf("%d %ss found", count, what)
}

// fmtLinkStatus is a link's RSCS status word (OU p.229 filters): "connect"
// while signed on; "inactive" when it will not come up by itself: held
// (drop, drain, or the connect timeout gave up) on a link that dials out;
// otherwise "active": dialling, signing on, waiting to retry or
// (accept-only, which takes calls even when held) waiting for the peer.
func fmtLinkStatus(l LinkStatus) string {
	switch {
	case linkConnected(l):
		return "connect"
	case l.Held && l.Addr != "":
		return "inactive"
	}
	return "active"
}

// fmtLinksHeader is DMT677I's two header lines, verbatim (MC p.99 and
// Table 2 p.205; OU p.229): "Line" over "Addr" in column 29.
func fmtLinksHeader() []string {
	return []string{
		"Link                         Line",
		"Name     Status     Type     Addr LU Name  Logmode  Queueing",
	}
}

// fmtLinkRow is one DMT677I row: name 8, status 10, type 8, line address
// 4, LU name 8, logmode 8, queueing. Every link is TCPNJE (RSCS's NJE over
// TCP/IP link type, OU p.205) and queues fifo; it has no device address
// (never an IP address here), LU name or logmode: "...".
func fmtLinkRow(l LinkStatus) string {
	return fmt.Sprintf("%-8s %-10s %-8s %-4s %-8s %-8s %s",
		strings.ToUpper(l.Name), fmtLinkStatus(l), "TCPNJE", "...", "...", "...", "fifo")
}

// fmtLinksTable is the DMT677I answer: DMT673I "No link defined" (MC p.99)
// without any link; else the header, the selected rows and the count line
// (no row selected: the count line alone, "0 links found").
func fmtLinksTable(defined int, links []LinkStatus) []string {
	if defined == 0 {
		return []string{"No link defined"}
	}
	if len(links) == 0 {
		return []string{fmtFound(0, "link")}
	}
	lines := fmtLinksHeader()
	for _, l := range links {
		lines = append(lines, fmtLinkRow(l))
	}
	return append(lines, fmtFound(len(links), "link"))
}

// knownNode is one node of the routing table: its name, the links it is
// sent on first (primary, up to 5 in RSCS, one here) and the alternate
// ("" = none).
type knownNode struct {
	name    string
	primary []string
	alt     string
}

// knownNodesOf selects the routing table from t: each link's node (sent on
// its own link, which has the node's name), then each route destination
// (primary the route's via, alternate its alt). As in RSCS the local node
// is not in it, and neither is the default route ("*"): RSCS's table has
// no row for it. A route to a node that has a link is left out: the node
// is reached over its link.
func knownNodesOf(local string, t topo) []knownNode {
	seen := map[string]bool{strings.ToUpper(local): true}
	var out []knownNode
	for _, l := range t.links {
		name := strings.ToUpper(l.Name)
		if !seen[name] {
			seen[name] = true
			out = append(out, knownNode{name: name, primary: []string{name}})
		}
	}
	for _, rs := range t.routes {
		name := strings.ToUpper(rs.Dest)
		if rs.Default || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, knownNode{name: name, primary: []string{strings.ToUpper(rs.Via)},
			alt: strings.ToUpper(rs.Alt)})
	}
	return out
}

// fmtNodesHeader is DMT636I's two header lines, verbatim (MC p.93 and
// Table 2 p.206; OU p.239): the 44 characters over the five primary-link
// columns, "Alternate"/"Link" in column 54.
func fmtNodesHeader() []string {
	return []string{
		"Node                                                  Alternate",
		"Name     --------------- Primary Links -------------- Link",
	}
}

// fmtNodeRow is one DMT636I row: node name 8, five primary links 8 each,
// the alternate link; an empty slot is "...".
func fmtNodeRow(k knownNode) string {
	cells := []string{k.name}
	for i := 0; i < 5; i++ {
		p := "..."
		if i < len(k.primary) && k.primary[i] != "" {
			p = k.primary[i]
		}
		cells = append(cells, p)
	}
	alt := k.alt
	if alt == "" {
		alt = "..."
	}
	return fmt.Sprintf("%-8s %-8s %-8s %-8s %-8s %-8s %s",
		cells[0], cells[1], cells[2], cells[3], cells[4], cells[5], alt)
}

// fmtNodesTable is the DMT636I answer: the header, one row per node and
// the count line; DMT672I "No node defined" (MC p.98) for an empty table.
func fmtNodesTable(nodes []knownNode) []string {
	if len(nodes) == 0 {
		return []string{"No node defined"}
	}
	lines := fmtNodesHeader()
	for _, k := range nodes {
		lines = append(lines, fmtNodeRow(k))
	}
	return append(lines, fmtFound(len(nodes), "node"))
}

// findNode selects name's row of the routing table in t; isLocal reports
// that name is the local node, found that it has a row.
func findNode(local string, t topo, name string) (k knownNode, isLocal, found bool) {
	if strings.EqualFold(name, local) {
		return knownNode{}, true, false
	}
	for _, k := range knownNodesOf(local, t) {
		if strings.EqualFold(k.name, name) {
			return k, false, true
		}
	}
	return knownNode{}, false, false
}

// answerNodeRoute is QUERY NODE nodeid [PATH] and QUERY nodeid PATH. RSCS
// sends PATH on hop by hop and every node on the way answers (OU pp.188,
// 206-207); gonje does not propagate commands, so PATH is answered here
// alone, with this node's own row (its first hop and alternate). A node
// reached only by the default route is not in the table: not defined.
func answerNodeRoute(local string, t topo, name string) []string {
	k, isLocal, found := findNode(local, t, name)
	switch {
	case isLocal:
		return []string{fmtLocalNode(name)}
	case !found:
		return []string{fmtNotDefined(name)}
	}
	return append(fmtNodesHeader(), fmtNodeRow(k))
}

// fmtLocalNode is DMT695I "locid is the local node" (MC p.103).
func fmtLocalNode(name string) string { return strings.ToUpper(name) + " is the local node" }

// fmtNotDefined is DMT310E "Location locid is not defined" (MC p.54):
// neither a direct link nor an indirect route.
func fmtNotDefined(name string) string {
	return "Location " + strings.ToUpper(name) + " is not defined"
}

// answerQueryID is QUERY nodeid (OU p.187 usage note 3): a LINK of that
// name first (the DMT677I header and its row), else a NODE (the DMT636I
// block), else the local node (DMT695I) or "not defined" (DMT310E).
func answerQueryID(local string, t topo, name string) []string {
	for _, l := range t.links {
		if strings.EqualFold(l.Name, name) {
			return append(fmtLinksHeader(), fmtLinkRow(l))
		}
	}
	return answerNodeRoute(local, t, name)
}

// queryFiles is Q FILES, gonje's own: how many files the inbox holds and
// how many wait per link. Counts only, never a file name.
func (n *Node) queryFiles(links []LinkStatus) []string {
	inbox := 0
	if ents, err := os.ReadDir(n.cfg.RecvDir); err == nil {
		for _, e := range ents {
			if !e.IsDir() {
				inbox++
			}
		}
	}
	lines := []string{fmt.Sprintf("%d file(s) received", inbox)}
	for _, s := range links {
		lines = append(lines, fmt.Sprintf("  %d file(s) queued for %s", s.Queued, s.Name))
	}
	return lines
}

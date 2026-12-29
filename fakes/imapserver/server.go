// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package imapserver is an in-process IMAP server on 127.0.0.1 for tests, the Go port of the
// app's FakeIMAPServer (Sources/OutwrightFakes): one account (User, Password), folders by their
// wire names (modified UTF-7). It speaks IMAP4rev1 with IDLE, UIDPLUS, SPECIAL-USE, ENABLE,
// CONDSTORE and QRESYNC and, unless told not to, MOVE and UNSELECT; XOAUTH2 (and SASL-IR) once
// given a token with AcceptToken. It serves TLS from the first byte (Options.TLS) or offers
// STARTTLS (Options.StartTLS), refusing LOGIN and AUTHENTICATE until the upgrade.
//
// Start(t, Options) *Server starts one for the test; it stops at the test's end.
//
// Where it is: Host, Port; Stop ends it early.
//
// Seeding and inspection: AddFolder, Deliver, Messages, SetUIDValidity, Renumber,
// HighestModSeq, RewindModSeq.
//
// Counters and state: LoginAttempts, PeakSignedIn, LimitRefusals, IDRequests,
// TokenAttempts, OpenSessions, IdlingSessions, SessionStarts, LoginRefusals, ServedCommands,
// ForgetServedCommands, WaitUntilIdling.
//
// Controls (how the fake answers like other servers): DropNextConnection, DropAtAppend,
// KeepFoldersUnderInbox, RefuseNextAppend, LeaveOutOfList,
// StopAnswering, RefuseStores, WithholdBody, HoldBodies, ReleaseBodies, OmitUIDNext, HoldSelects, ReleaseSelects,
// AnswerResyncBeforeClosed, WithholdUnselect, StripStartTLS; KeepDovecotLimits (Dovecot's
// connection and line limits); Identify (ID); OfferMetadata, RefuseMetadataWrites, FailMetadata
// and ServerMetadata (RFC 5464 server entries);
// OnAppend (a push script's hook); AcceptPassword; AcceptToken, OfferSASLIR (XOAUTH2), OfferOAuthBearer;
// OfferCondstoreOnly, OfferNoCondstore, WithholdModSeq, RefuseNextQResyncSelect (RFC 7162);
// OfferNotify, OfferCompress, OfferESearch, OfferBinary (RFC 5465, 4978, 4731, 3516), with
// NotifyingSessions and CompressedBytes; AskToWait and ByeAtGreeting (RFC 5530's asks to wait).
package imapserver

import (
	"crypto/tls"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes"
)

// The one account the fake has.
const (
	User     = "jk@example.org"
	Password = "secret"
)

// Options is what the server offers from its start.
type Options struct {
	// StartTLS makes the server offer STARTTLS and refuse LOGIN and AUTHENTICATE before it.
	StartTLS bool
	// NoMove and NoUIDPlus leave MOVE and UIDPLUS out.
	NoMove, NoUIDPlus bool
	// TLS, when set, is TLS from the first byte.
	TLS *tls.Config
	// STARTTLSConfig is the config STARTTLS upgrades with (required when StartTLS is set).
	STARTTLSConfig *tls.Config
}

type stored struct {
	uid          uint32
	flags        map[string]bool
	data         []byte
	internalDate time.Time
	modSeq       uint64
	// bodyWithheld: its whole body is never sent (a server that cannot read a broken message).
	bodyWithheld bool
	// emailID is the message's id across folders (Gmail's X-GM-MSGID, RFC 8474's EMAILID).
	emailID uint64
}

type folder struct {
	specialUse    string
	uidValidity   uint32
	uidNext       uint32
	messages      []stored
	highestModSeq uint64
	expunged      []expunged
}

type session struct {
	out           *outbox
	conn          *fakes.Conn
	authenticated bool
	selected      string
	// told is the selected folder's next UID when the session was last told of its size
	// (SELECT, or an EXISTS while idling): a delivery since then is told when its IDLE begins.
	told    uint32
	idleTag string
	// saslTag is an AUTHENTICATE waiting for its response (saslAwaitingAck: after the error
	// challenge).
	saslTag         string
	saslAwaitingAck bool
	saslBearer      bool // the AUTHENTICATE under way is OAUTHBEARER, not XOAUTH2
	// commandsLeft is how many more commands are served; -1 for no limit.
	commandsLeft int
	enabled      map[string]bool
	tls          bool
	// notify is the mailboxes a NOTIFY SET names (extensions.go); compressed: COMPRESS is on.
	notify     map[string]bool
	compressed bool
}

// outcome is what serving a command leaves: whether to close the connection, and work to do
// once the server's lock is let go (that work says whether to close).
type outcome struct {
	close bool
	after func() bool
}

var keepOpen = outcome{}

// Server is the fake. It is safe for concurrent use; each connection is served on a goroutine
// of its own.
type Server struct {
	// refuseInUse: RENAME and DELETE of a folder a session has selected are NO [INUSE].
	refuseInUse bool
	opts        Options
	listener    *fakes.Listener

	mu          sync.Mutex
	stopped     bool
	idleWaiters []chan struct{}
	folderOrder []string
	folders     map[string]*folder
	sessions    map[int]*session
	nextSession int
	startTimes  []time.Time
	refusals    []time.Time
	pendingDrop int
	silent      bool
	unlisted    map[string]bool
	// subscribed is the folders SUBSCRIBE added; refused the commands Refuse set to refuse.
	subscribed    map[string]bool
	refused       map[string]*refusal
	delimiter     string
	underInbox    bool
	namespace     bool
	appendDrop    *appendDrop
	appendRefusal string

	// omitSizes: FETCH answers no RFC822.SIZE (a server that leaves it out); sizeAs, when not
	// negative, is the RFC822.SIZE it answers for every message (a server's estimate).
	omitSizes bool
	sizeAs    int
	// partSizeAs, when not negative, is the size BODYSTRUCTURE answers for every part (a server
	// that lies about them); fetchedBytes counts the bytes of the FETCH answers sent.
	partSizeAs   int
	fetchedBytes int
	// ranges is how a range of a whole message is answered: rangesKept, rangesIgnored (the whole
	// message) or rangesFromStart (from offset 0 whatever was asked); changing makes every range
	// read come from another making of the message (its bytes past the first 100 changed each
	// time), and nilFrom, when not negative, answers NIL for a range that starts that many bytes
	// before the message's end or later.
	ranges     int
	changing   bool
	reads      int
	nilFrom    int
	rangeReads int

	heldSelects map[string]bool
	// holdsSearches leaves every SEARCH unanswered until ReleaseSearches, searchesHeldIn those in
	// the folders it holds (by key); fetchesHeld every FETCH (HoldFetches), logoutsHeld every
	// LOGOUT (HoldLogouts). heldNow is how many commands a hold keeps unanswered now (Held).
	holdsSearches  bool
	searchesHeldIn map[string]bool
	fetchesHeld    bool
	logoutsHeld    bool
	// logoutEndsHeld: a session that answered LOGOUT stays signed in, its connection open, until
	// ReleaseLogoutEnds (HoldLogoutEnds).
	logoutEndsHeld bool
	heldNow        int
	// nextSearchHeld: the next SEARCH is to be held (HoldNextSearch); searchOnceHeld: it is held
	// until ReleaseSearches.
	nextSearchHeld, searchOnceHeld bool
	omitsUIDNext                   bool
	refusesStores                  bool
	// permanentFlags is what a SELECT says in PERMANENTFLAGS; nil says nothing. permanentFlagsIn
	// is what it says in one folder, before permanentFlags.
	permanentFlags   *string
	permanentFlagsIn map[string]string
	// wholeFetches counts each message's FETCHes of its whole body (BODY.PEEK[] or BODY[], not a
	// range or a part), by its folder's key and UID.
	wholeFetches       map[string]map[uint32]int
	refusesQResync     bool
	resyncBeforeClosed bool
	offersUnselect     bool
	resyncOffer        resyncOffer
	modSeqWithheld     map[string]bool
	served             []string
	loginAttempts      int
	dovecot            *dovecotLimits
	peakSignedIn       int
	limitRefusals      int
	oauthTokens        map[string]string
	offersSASLIR       bool
	offersBearer       bool
	bearerOpenID       string
	authenticates      int
	identity           map[string]string
	idRequests         int
	appendHandlers     []func(path string, data []byte)
	loginHandlers      []func()
	tokenAttempts      []fakes.TokenAttempt
	stripsStartTLS     bool
	password           string
	meta               metadata
	// gmail: the server is Gmail (BeGmail); objectID: it offers OBJECTID (OfferObjectID).
	gmail, objectID bool
	// hidden are the Gmail folders shown to no IMAP client (HideFromIMAP).
	hidden      map[string]bool
	nextEmailID uint64
	// ext is NOTIFY, COMPRESS=DEFLATE, ESEARCH and BINARY as offered (extensions.go).
	ext extensions

	// sent is the bytes written to every connection so far (Sent).
	sent atomic.Int64
	// fetchDropAfter, when above zero, is how many bodies the next FETCH of whole bodies sends
	// before its connection is cut (DropFetchAfter); bodyRefusal answers every FETCH of whole bodies
	// (RefuseBodyFetches); appendsHeld keeps APPENDs unanswered (HoldAppends).
	fetchDropAfter int
	// fetchHoldAfter, when above zero, is how many bodies the next FETCH of whole bodies sends
	// before the rest of its answer is held until fetchRest closes (HoldFetchAfter).
	fetchHoldAfter int
	fetchRest      chan struct{}
	bodyRefusal    string
	// bodyRefusedOf answers FETCHes of whole bodies naming one message, by folder and uid
	// (RefuseBodyOf).
	bodyRefusedOf map[string]map[uint32]string
	appendsHeld   bool
	// bodiesHeld keeps FETCHes of whole bodies unanswered (HoldBodies).
	bodiesHeld bool
	// searching is how many SEARCHes are being served now, peakSearching the most at once.
	searching, peakSearching int
	// afterStartTLS is a line written after the STARTTLS answer, before the handshake
	// (SendAfterStartTLS).
	afterStartTLS string
	// before and beforeVerbs are Before's hook.
	before      func()
	beforeVerbs []string
	// asks is the commands asked to wait (AskToWait), by verb; byes how many more connections
	// are turned away at the greeting with byeCode (ByeAtGreeting).
	asks    map[string]*asking
	byes    int
	byeCode string
}

type appendDrop struct {
	path         string
	afterStoring bool
}

// Start starts a server on 127.0.0.1 for the length of the test.
func Start(t testing.TB, o Options) *Server {
	t.Helper()
	if o.StartTLS && o.STARTTLSConfig == nil {
		t.Fatal("imapserver: StartTLS needs a STARTTLSConfig")
	}
	s := &Server{
		opts:           o,
		folderOrder:    []string{"INBOX"},
		folders:        map[string]*folder{"INBOX": {uidValidity: 1, uidNext: 1, highestModSeq: 1}},
		sessions:       map[int]*session{},
		pendingDrop:    -1,
		sizeAs:         -1,
		partSizeAs:     -1,
		nilFrom:        -1,
		unlisted:       map[string]bool{},
		hidden:         map[string]bool{},
		subscribed:     map[string]bool{},
		refused:        map[string]*refusal{},
		delimiter:      "/",
		heldSelects:    map[string]bool{},
		searchesHeldIn: map[string]bool{},
		offersUnselect: true,
		modSeqWithheld: map[string]bool{},
		oauthTokens:    map[string]string{},
		offersSASLIR:   true,
		password:       Password,
	}
	s.listener = fakes.Listen(t, fakes.Options{TLS: o.TLS}, s.serve)
	t.Cleanup(s.Stop)
	return s
}

// Host is the address the server listens on.
func (s *Server) Host() string { return s.listener.Host() }

// Port is the port the system chose.
func (s *Server) Port() uint16 { return s.listener.Port() }

// Stop closes the listener and every connection, and lets WaitUntilIdling return. The test's end
// does it too.
func (s *Server) Stop() {
	s.mu.Lock()
	s.stopped = true
	s.wakeIdleWaiters()
	s.mu.Unlock()
	s.listener.Close()
}

func (s *Server) wakeIdleWaiters() {
	for _, w := range s.idleWaiters {
		close(w)
	}
	s.idleWaiters = nil
}

func (s *Server) serve(c *fakes.Conn) {
	out := newOutbox(c, &s.sent)
	defer out.wait()
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	id := s.nextSession
	s.nextSession++
	s.startTimes = append(s.startTimes, time.Now())
	sess := &session{out: out, conn: c, commandsLeft: s.pendingDrop, enabled: map[string]bool{}, tls: s.opts.TLS != nil}
	s.pendingDrop = -1
	if bye, ok := s.byeGreeting(); ok {
		out.send(wireLine(bye))
		s.mu.Unlock()
		return
	}
	s.sessions[id] = sess
	out.send(wireLine("* OK [CAPABILITY " + s.greetingCapabilities(sess) + "] Fake IMAP ready"))
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.sessions, id)
		s.mu.Unlock()
	}()
	longest := 0
	for {
		command, ok := readCommand(c, out, &longest)
		if !ok {
			return
		}
		s.runBefore(command)
		s.mu.Lock()
		if sess.commandsLeft == 0 {
			s.mu.Unlock()
			return
		}
		if s.dovecot != nil && longest > s.dovecot.lineBytes {
			longest = 0
			tag := "*"
			if cmd, ok := parseCommand(command); ok {
				tag = cmd.tag
			}
			s.reply(id, tag+" BAD Error in IMAP command received by server: Too long argument.")
			s.mu.Unlock()
			continue
		}
		longest = 0
		if sess.commandsLeft > 0 {
			sess.commandsLeft--
		}
		if sess.idleTag == "" {
			s.record(command)
		}
		selected := sess.selected
		searching := s.startSearch(command)
		s.mu.Unlock()
		s.slowAnswer(c, command, selected)
		s.mu.Lock()
		o := s.handle(id, command)
		if searching {
			s.searching--
		}
		s.mu.Unlock()
		if o.after != nil && o.after() {
			return
		}
		if o.close {
			s.holdLogoutEnd(command)
			return
		}
	}
}

// Before runs f once, as the next command named one of verbs arrives, before it is served: what
// another client does between two of the client's commands.
func (s *Server) Before(f func(), verbs ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.before, s.beforeVerbs = f, verbs
}

// runBefore runs the hook Before set for line, outside the lock.
func (s *Server) runBefore(line []byte) {
	s.mu.Lock()
	f := s.before
	if cmd, ok := parseCommand(line); !ok || !slices.Contains(s.beforeVerbs, cmd.verb) {
		f = nil
	} else if f != nil {
		s.before = nil
	}
	s.mu.Unlock()
	if f != nil {
		f()
	}
}

type command struct {
	tag       string
	verb      string
	arguments []token
	byUID     bool
}

func parseCommand(b []byte) (command, bool) {
	tokens, ok := parseTokens(b)
	if !ok || len(tokens) < 2 || tokens[0].kind != atomToken || tokens[1].kind != atomToken {
		return command{}, false
	}
	cmd := command{tag: tokens[0].atom, verb: strings.ToUpper(tokens[1].atom), arguments: tokens[2:]}
	if cmd.verb == "UID" && len(cmd.arguments) > 0 && cmd.arguments[0].kind == atomToken {
		cmd.verb = strings.ToUpper(cmd.arguments[0].atom)
		cmd.byUID = true
		cmd.arguments = cmd.arguments[1:]
	}
	return cmd, true
}

func (s *Server) handle(id int, b []byte) outcome {
	sess := s.sessions[id]
	if sess == nil {
		return outcome{close: true}
	}
	if s.silent {
		return keepOpen
	}
	if sess.saslTag != "" {
		return s.continueAuthentication(id, string(b))
	}
	if sess.idleTag != "" {
		tag := sess.idleTag
		sess.idleTag = ""
		if strings.ToUpper(string(b)) == "DONE" {
			s.reply(id, tag+" OK IDLE terminated")
		} else {
			s.reply(id, tag+" BAD Expected DONE")
		}
		return keepOpen
	}
	cmd, ok := parseCommand(b)
	if !ok {
		s.reply(id, "* BAD Unreadable command")
		return keepOpen
	}
	if s.asksToWait(id, cmd) {
		return keepOpen
	}
	if o, handled := s.handleSession(id, cmd); handled {
		return o
	}
	if !sess.authenticated {
		s.reply(id, cmd.tag+" BAD Sign in first")
		return keepOpen
	}
	return s.handleMailbox(id, cmd)
}

// handleSession serves the commands allowed before signing in; handled is false for any other.
func (s *Server) handleSession(id int, cmd command) (outcome, bool) {
	tag := cmd.tag
	sess := s.sessions[id]
	switch cmd.verb {
	case "CAPABILITY":
		if sess.authenticated {
			s.reply(id, "* CAPABILITY "+s.capabilityList(sess))
		} else {
			s.reply(id, "* CAPABILITY "+s.greetingCapabilities(sess))
		}
		s.reply(id, tag+" OK CAPABILITY completed")
	case "NOOP":
		s.reply(id, tag+" OK NOOP completed")
	case "LOGOUT":
		s.reply(id, "* BYE Fake IMAP logging out")
		s.reply(id, tag+" OK LOGOUT completed")
		return outcome{close: true}, true
	case "STARTTLS":
		return s.startTLS(id, tag), true
	case "LOGIN":
		return s.login(id, tag, cmd.arguments), true
	case "AUTHENTICATE":
		return s.authenticate(id, tag, cmd.arguments), true
	case "ID":
		s.answerID(id, tag)
	default:
		return keepOpen, false
	}
	return keepOpen, true
}

func (s *Server) handleMailbox(id int, cmd command) outcome {
	tag, arguments := cmd.tag, cmd.arguments
	switch {
	case cmd.verb == "LIST":
		s.list(id, tag, arguments)
	case cmd.verb == "LSUB":
		s.lsub(id, tag)
	case cmd.verb == "RENAME":
		s.rename(id, tag, arguments)
	case cmd.verb == "DELETE":
		s.deleteFolder(id, tag, arguments)
	case cmd.verb == "SUBSCRIBE" || cmd.verb == "UNSUBSCRIBE":
		s.subscribe(id, tag, arguments, cmd.verb == "SUBSCRIBE")
	case cmd.verb == "STATUS":
		s.status(id, tag, arguments)
	case cmd.verb == "SELECT" || cmd.verb == "EXAMINE":
		s.answerSelect(id, tag, arguments)
	case cmd.verb == "UNSELECT":
		s.unselect(id, tag)
	case cmd.verb == "CREATE":
		s.create(id, tag, arguments)
	case cmd.verb == "APPEND":
		return s.append(id, tag, arguments)
	case cmd.verb == "ENABLE":
		s.enable(id, tag, arguments)
	case cmd.verb == "NOTIFY" && s.ext.notify:
		s.notifySet(id, tag, arguments)
	case cmd.verb == "COMPRESS" && s.ext.compress:
		return s.compressStart(id, tag, arguments)
	case cmd.verb == "IDLE":
		sess := s.sessions[id]
		sess.idleTag = tag
		s.reply(id, "+ idling")
		if f := s.folders[sess.selected]; f != nil && f.uidNext > sess.told {
			sess.told = f.uidNext
			s.reply(id, "* "+itoa(len(f.messages))+" EXISTS")
		}
		s.wakeIdleWaiters()
	default:
		s.handleMessages(id, cmd)
	}
	return keepOpen
}

func (s *Server) handleMessages(id int, cmd command) {
	tag, arguments, byUID := cmd.tag, cmd.arguments, cmd.byUID
	switch {
	case cmd.verb == "SEARCH":
		s.search(id, tag, arguments, byUID)
	case cmd.verb == "FETCH":
		s.fetch(id, tag, arguments, byUID)
	case cmd.verb == "STORE" && s.refusesStores:
		s.reply(id, tag+" NO Flags cannot be changed")
	case cmd.verb == "STORE":
		s.storeFlags(id, tag, arguments, byUID)
	case cmd.verb == "COPY":
		s.copy(id, tag, arguments, byUID, false)
	case cmd.verb == "MOVE" && !s.opts.NoMove:
		s.copy(id, tag, arguments, byUID, true)
	case cmd.verb == "EXPUNGE":
		s.expunge(id, tag, arguments, byUID)
	case cmd.verb == "GETMETADATA" && s.meta.offered:
		s.getMetadata(id, tag, arguments)
	case cmd.verb == "SETMETADATA" && s.meta.offered:
		s.setMetadata(id, tag, arguments)
	case cmd.verb == "NAMESPACE" && s.namespace:
		s.reply(id, `* NAMESPACE (("INBOX." ".")) NIL NIL`)
		s.reply(id, tag+" OK NAMESPACE completed")
	default:
		s.reply(id, tag+" BAD Unknown command")
	}
}

// offersStartTLS is whether STARTTLS is offered to the session now.
func (s *Server) offersStartTLS(sess *session) bool {
	return s.opts.StartTLS && !s.stripsStartTLS && !sess.tls
}

// startTLS answers STARTTLS: once offered, the upgrade, else BAD as the Swift fake did when it
// was not offered.
func (s *Server) startTLS(id int, tag string) outcome {
	sess := s.sessions[id]
	if !s.offersStartTLS(sess) {
		s.reply(id, tag+" BAD STARTTLS not offered")
		return keepOpen
	}
	answer := tag + " OK Begin TLS negotiation now"
	if s.afterStartTLS != "" {
		answer += "\r\n" + s.afterStartTLS
	}
	s.reply(id, answer)
	cfg := s.opts.STARTTLSConfig
	return outcome{after: func() bool {
		sess.out.flush()
		if sess.conn.StartTLS(cfg) != nil {
			return true
		}
		s.mu.Lock()
		sess.tls = true
		s.mu.Unlock()
		return false
	}}
}

// reply sends a line to the session, if it is still there.
func (s *Server) reply(id int, text string) {
	if sess := s.sessions[id]; sess != nil {
		sess.out.send(wireLine(text))
	}
}

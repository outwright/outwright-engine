// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davserver

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// CardDAV is a fake CardDAV server: address books under /books/, cards at <book><uid>.vcf.
// /.well-known/carddav redirects to the principal (or where RedirectWellKnown says) without
// asking for credentials.
type CardDAV struct {
	*core
	offersSync bool
	books      map[string]*book
	bookCount  int
	// syncPageSize answers sync-collection in pages of this many members; 0 answers all at once.
	syncPageSize     int
	syncWithoutETags bool
	dropPut          bool
	// failingStatus answers PUT and DELETE with it, failingCount more times, without carrying
	// them out.
	failingStatus, failingCount int
	// foreignMembers are book path → absolute hrefs on another origin, listed with the book's own.
	foreignMembers map[string][]string
	// renameNew keeps a new card under a name and UID of the server's own, told in Location (as
	// Google's CardDAV does); renamed counts them.
	renameNew bool
	renamed   int
	// google answers as Google's CardDAV does (BeGoogle).
	google bool
}

type card struct {
	vcard, etag string
	modified    int
}

type book struct {
	name     string
	readOnly bool
	cards    map[string]*card
	removed  map[string]int
	ctag     int
}

const bookHome = "/books/"

// StartCardDAV starts a fake CardDAV server for the length of the test.
func StartCardDAV(t testing.TB, o Options) *CardDAV {
	t.Helper()
	s := &CardDAV{core: newCore(o, "/.well-known/carddav"), offersSync: !o.NoSyncCollection,
		books: map[string]*book{}, foreignMembers: map[string][]string{}}
	s.start(t, o, s)
	return s
}

func (s *CardDAV) store(vcard, uid, path string) string {
	b, ok := s.books[path]
	if !ok {
		return ""
	}
	now := s.bump()
	etag := `"` + strconv.Itoa(now) + `"`
	b.cards[uid] = &card{vcard: vcard, etag: etag, modified: now}
	delete(b.removed, uid)
	b.ctag = now
	return etag
}

func (s *CardDAV) remove(uid, path string) {
	b, ok := s.books[path]
	if !ok || b.cards[uid] == nil {
		return
	}
	now := s.bump()
	delete(b.cards, uid)
	b.removed[uid] = now
	b.ctag = now
}

func (s *CardDAV) locate(path string) (where place, collection, uid string) {
	switch {
	case path == "/" || path == principal:
		return atPrincipal, "", ""
	case path == bookHome:
		return atHome, "", ""
	case s.books[path] != nil:
		return atCollection, path, ""
	}
	collection, uid, ok := locateMember(path, ".vcf")
	if !ok || s.books[collection] == nil {
		return nowhere, "", ""
	}
	return atMember, collection, uid
}

func (s *CardDAV) dropsAnswer(r request) bool {
	if r.method != http.MethodPut || !s.dropPut {
		return false
	}
	s.dropPut = false
	return true
}

func (s *CardDAV) preempt(r request) (answer, bool) {
	if r.method != http.MethodPut && r.method != http.MethodDelete || s.failingCount <= 0 {
		return answer{}, false
	}
	s.failingCount--
	return respond(s.failingStatus), true
}

func (s *CardDAV) handle(r request) answer {
	switch r.method {
	case "PROPFIND":
		return s.propfind(r)
	case "REPORT":
		return s.report(r)
	case http.MethodGet:
		return s.get(r)
	case http.MethodPut:
		return s.put(r)
	case http.MethodDelete:
		return s.delete(r)
	}
	return respond(http.StatusMethodNotAllowed)
}

func (s *CardDAV) get(r request) answer {
	where, path, uid := s.locate(r.path)
	switch where {
	case atMember:
		c := s.books[path].cards[uid]
		if c == nil {
			return respond(http.StatusNotFound)
		}
		return answer{http.StatusOK, [][2]string{{"Content-Type", "text/vcard; charset=utf-8"}, {"ETag", c.etag}}, c.vcard}
	case nowhere:
		return respond(http.StatusNotFound)
	}
	return answer{http.StatusOK, [][2]string{{"Content-Type", "text/plain"}}, "CardDAV"}
}

func (s *CardDAV) put(r request) answer {
	where, path, uid := s.locate(r.path)
	if where != atMember {
		return respond(http.StatusConflict)
	}
	b := s.books[path]
	existing := b.cards[uid]
	etag := ""
	if existing != nil {
		etag = existing.etag
	}
	if refusal, ok := putRefusal(r, etag, existing != nil, b.readOnly); ok {
		return refusal
	}
	if existing == nil && s.renameNew {
		s.renamed++
		own := "srv-" + strconv.Itoa(s.renamed)
		newETag := s.store(replaceUID(r.body, own), own, path)
		return respond(http.StatusCreated, [2]string{"ETag", newETag}, [2]string{"Location", path + own + ".vcf"})
	}
	newETag := s.store(r.body, uid, path)
	status := http.StatusNoContent
	if existing == nil {
		status = http.StatusCreated
	}
	return respond(status, [2]string{"ETag", newETag})
}

func (s *CardDAV) delete(r request) answer {
	where, path, uid := s.locate(r.path)
	if where != atMember || s.books[path].cards[uid] == nil {
		return respond(http.StatusNotFound)
	}
	b := s.books[path]
	if refusal, ok := deleteRefusal(r, b.cards[uid].etag, b.readOnly); ok {
		return refusal
	}
	s.remove(uid, path)
	return respond(http.StatusNoContent)
}

// The test controls.

// AddBook makes an address book and is its URL.
func (s *CardDAV) AddBook(name string, readOnly bool) *url.URL {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bookCount++
	path := bookHome + "b" + strconv.Itoa(s.bookCount) + "/"
	s.books[path] = &book{name: name, readOnly: readOnly, cards: map[string]*card{}, removed: map[string]int{}, ctag: s.bump()}
	return s.URL(path)
}

// PutCard stores vcard as uid in book.
func (s *CardDAV) PutCard(vcard, uid string, book *url.URL) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.store(vcard, uid, key(book))
}

// RemoveCard removes uid from book.
func (s *CardDAV) RemoveCard(uid string, book *url.URL) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remove(uid, key(book))
}

// RemoveBook removes the address book.
func (s *CardDAV) RemoveBook(book *url.URL) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.books, key(book))
	s.revision++
}

// Cards are book's cards, uid → vCard text.
func (s *CardDAV) Cards(book *url.URL) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	if b := s.books[key(book)]; b != nil {
		for uid, c := range b.cards {
			out[uid] = c.vcard
		}
	}
	return out
}

// ETag is the ETag of uid in book; empty for none.
func (s *CardDAV) ETag(uid string, book *url.URL) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.books[key(book)]; b != nil && b.cards[uid] != nil {
		return b.cards[uid].etag
	}
	return ""
}

// PageSyncCollection answers sync-collection with at most size members, then a 507 for the
// collection and a token to go on from (RFC 6578 › 3.6); 0 answers everything at once.
func (s *CardDAV) PageSyncCollection(size int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncPageSize = size
}

// DropNextPutAnswer carries the next PUT out and never answers it: the connection closes.
func (s *CardDAV) DropNextPutAnswer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropPut = true
}

// FailWrites answers the next count PUTs and DELETEs with status, without carrying them out.
func (s *CardDAV) FailWrites(status, count int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failingStatus, s.failingCount = status, count
}

// OmitSyncETags lists changed members in sync-collection without their ETags.
func (s *CardDAV) OmitSyncETags(omit bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncWithoutETags = omit
}

// AddForeignMember lists href (an absolute URL on another origin) as a member of book in
// PROPFIND, sync-collection and multiget answers.
func (s *CardDAV) AddForeignMember(href string, book *url.URL) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.foreignMembers[key(book)] = append(s.foreignMembers[key(book)], href)
}

// RenameNew makes the server keep each new card under a name and UID of its own, given in
// Location, as Google's CardDAV does.
func (s *CardDAV) RenameNew() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.renameNew = true
}

// BeGoogle answers as Google's CardDAV does (seen 2026-11-26): sync-collection without a token is
// refused with a 400, one with a token it no longer knows with a 400 naming valid-sync-token, and
// the home's listing leaves each book's sync-token and ctag out, which the book's own PROPFIND
// gives.
func (s *CardDAV) BeGoogle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.google = true
}

// replaceUID is the vCard with its UID line made uid.
func replaceUID(vcard, uid string) string {
	lines := strings.Split(vcard, "\r\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.ToUpper(line), "UID:") {
			lines[i] = "UID:" + uid
		}
	}
	return strings.Join(lines, "\r\n")
}

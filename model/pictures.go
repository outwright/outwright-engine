// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// maxPictureSender is the longest address or domain the list of picture senders keeps (RFC 5321's
// path, less its brackets).
const maxPictureSender = 254

// PictureSender is text naming a sender the owner always downloads pictures from, as the list
// keeps it: an address (bo@example.org) or a domain (example.org), trimmed, the address's own part
// lowercased and the domain in IDNA's ASCII form (xn--…, its case mapped as UTS 46 maps it), so a
// domain written either way is one. Text holding a zero-width joiner or non-joiner (some Persian
// and Indic domains need one) is refused with the other hidden characters. ok is false for
// text that is neither: an empty part, a space, a control or an invisible character, more than
// one @, a domain IDNA does not take or without a dot, and a domain alone that is a public suffix
// (co.uk) or a mail provider's everyone shares (gmail.com): that would be nearly anyone's mail.
func PictureSender(text string) (string, bool) {
	sender, domain, isAddress := pictureSender(text)
	if sender == "" || (!isAddress && sharedDomain(domain)) {
		return "", false
	}
	return sender, true
}

// PictureSendersOf is what names an address's sender in the list of picture senders: the address
// and its domain, as PictureSender keeps them; none for text that is no address.
func PictureSendersOf(address string) []string {
	sender, domain, isAddress := pictureSender(address)
	if sender == "" || !isAddress {
		return nil
	}
	return []string{sender, domain}
}

// PictureChoices is what Always download may offer for a From address: the address, and its
// domain when the list would keep it; both "" for text that is no address.
func PictureChoices(from string) (address, domain string) {
	names := PictureSendersOf(from)
	if len(names) != 2 {
		return "", ""
	}
	if sharedDomain(names[1]) {
		return names[0], ""
	}
	return names[0], names[1]
}

// pictureSender is text read as an address or a domain, lowercased with its domain in ASCII, and
// that domain; sender "" for text that is neither.
func pictureSender(text string) (sender, domain string, isAddress bool) {
	if !utf8.ValidString(text) {
		return "", "", false
	}
	text = strings.TrimSpace(text)
	if text == "" || len(text) > maxPictureSender || strings.ContainsFunc(text, isHiddenRune) {
		return "", "", false
	}
	// The address's own part is lowercased; the domain's case IDNA maps (UTS 46), which lowering
	// first would not do alike (a dotted capital I is no i).
	local, domain, isAddress := strings.Cut(text, "@")
	if !isAddress {
		domain, local = local, ""
	} else if local == "" {
		return "", "", false
	}
	local = strings.ToLower(local)
	if strings.ContainsFunc(local, isHiddenRune) {
		return "", "", false
	}
	ascii, err := idna.Lookup.ToASCII(domain)
	if err != nil || !isDomain(ascii) {
		return "", "", false
	}
	// A label in IDNA's form must read back: xn--a is no label.
	if _, err := idna.Lookup.ToUnicode(ascii); err != nil {
		return "", "", false
	}
	sender = ascii
	if isAddress {
		sender = local + "@" + ascii
	}
	if len(sender) > maxPictureSender {
		return "", "", false
	}
	return sender, ascii, isAddress
}

// isDomain is whether text is a domain of at least two labels, each of lowercase letters, digits
// and hyphens (a label's IDNA form included), none empty or starting or ending with a hyphen.
func isDomain(text string) bool {
	if !strings.Contains(text, ".") {
		return false
	}
	for label := range strings.SplitSeq(text, ".") {
		if label == "" || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	return true
}

// IsSharedPictureDomain is whether text is a domain the list refuses only for being shared: a
// public suffix (co.uk), or a mail provider's that many people's addresses are at (gmail.com).
func IsSharedPictureDomain(text string) bool {
	sender, domain, isAddress := pictureSender(text)
	return sender != "" && !isAddress && sharedDomain(domain)
}

// PictureDomainAllowed is whether a kept domain may allow a sender's pictures: one the list would
// keep now. An entry an earlier rule kept and a later one refuses (a provider added to the list,
// a newer public suffix list) allows nothing.
func PictureDomainAllowed(domain string) bool {
	_, ok := PictureSender(domain)
	return ok
}

// sharedDomain is whether a domain (in ASCII) is a public suffix, or belongs to a mail provider
// whose addresses are many people's: allowing it would allow nearly anyone.
func sharedDomain(domain string) bool {
	registered, err := publicsuffix.EffectiveTLDPlusOne(domain)
	if err != nil {
		// A public suffix itself, or text with no registrable part.
		return true
	}
	if sharedMailDomains[registered] {
		return true
	}
	return bigProviderVariant(registered)
}

// bigProviders are the providers with a mail domain in a great many countries: one of their names
// under a country's suffix or a generic one (hotmail.co.il, yahoo.cl, aol.net) is theirs.
var bigProviders = map[string]bool{
	"hotmail": true, "outlook": true, "live": true, "msn": true, "yahoo": true, "gmx": true, "yandex": true,
	"aol": true,
}

// genericSuffixes are the generic top-level domains a big provider's name is theirs under.
var genericSuffixes = map[string]bool{"com": true, "net": true, "org": true, "info": true, "biz": true}

// bigProviderVariant is whether a registered domain is a big provider's name under a country's
// public suffix (its last label a two-letter ICANN country code: co.il, com.tw, cl) or a generic
// one; a company of that name under any other suffix, and every other name, is not.
func bigProviderVariant(registered string) bool {
	name, _, _ := strings.Cut(registered, ".")
	if !bigProviders[name] {
		return false
	}
	suffix, icann := publicsuffix.PublicSuffix(registered)
	if !icann {
		return false
	}
	top := suffix[strings.LastIndexByte(suffix, '.')+1:]
	return genericSuffixes[suffix] || (len(top) == 2 && top[0] >= 'a' && top[0] <= 'z' && top[1] >= 'a' && top[1] <= 'z')
}

// sharedMailDomains are the registered domains whose addresses are many people's mailboxes:
// consumer mail providers and the mail of large internet providers. The big providers' country
// domains are bigProviderVariant's.
var sharedMailDomains = sharedDomainList()

func sharedDomainList() map[string]bool {
	domains := map[string]bool{}
	for _, domain := range []string{
		"gmail.com", "googlemail.com", "msn.com", "windowslive.com", "ymail.com", "rocketmail.com",
		"aim.com", "icloud.com", "me.com", "mac.com", "proton.me", "protonmail.com", "protonmail.ch",
		"pm.me", "web.de", "mail.de", "t-online.de", "arcor.de", "posteo.de", "posteo.net", "mailbox.org",
		"1und1.de", "freenet.de", "fastmail.com", "fastmail.fm", "zoho.com", "zohomail.com", "mail.com",
		"email.com", "tutanota.com", "tutanota.de", "tuta.io", "tuta.com", "hey.com", "hushmail.com",
		"runbox.com", "disroot.org", "riseup.net", "inbox.com", "mail.ru", "bk.ru", "inbox.ru", "list.ru",
		"rambler.ru", "ya.ru", "qq.com", "foxmail.com", "163.com", "126.com", "yeah.net", "sina.com",
		"sina.cn", "sohu.com", "aliyun.com", "139.com", "naver.com", "daum.net", "hanmail.net", "nate.com",
		"docomo.ne.jp", "ezweb.ne.jp", "softbank.ne.jp", "rediffmail.com", "comcast.net", "verizon.net",
		"att.net", "sbcglobal.net", "bellsouth.net", "cox.net", "charter.net", "earthlink.net",
		"optonline.net", "frontier.com", "juno.com", "netzero.net", "shaw.ca", "rogers.com", "sympatico.ca",
		"btinternet.com", "sky.com", "talktalk.net", "virginmedia.com", "ntlworld.com", "blueyonder.co.uk",
		"bigpond.com", "optusnet.com.au", "xtra.co.nz", "orange.fr", "wanadoo.fr", "free.fr", "sfr.fr",
		"laposte.net", "neuf.fr", "bbox.fr", "libero.it", "virgilio.it", "alice.it", "tiscali.it", "tin.it",
		"email.it", "terra.com.br", "terra.es", "uol.com.br", "bol.com.br", "ig.com.br", "globo.com",
		"telefonica.net", "movistar.es", "sapo.pt", "ziggo.nl", "kpnmail.nl", "planet.nl", "home.nl",
		"telenet.be", "skynet.be", "bluewin.ch", "chello.at", "telia.com", "spray.se", "bredband.net",
		"comhem.se", "bahnhof.se", "tele2.se", "telenor.no", "online.no", "start.no", "jubii.dk", "mail.dk",
		"elisanet.fi", "luukku.com", "suomi24.fi", "seznam.cz", "centrum.cz", "atlas.cz", "post.cz",
		"azet.sk", "onet.pl", "op.pl", "wp.pl", "interia.pl", "o2.pl", "freemail.hu", "citromail.hu",
		"abv.bg", "ukr.net", "i.ua", "mail.bg",
	} {
		domains[domain] = true
	}
	return domains
}

// PictureSenderShown is what the owner reads of a kept sender: its domain in Unicode, unless a
// label of it mixes scripts (a Cyrillic а among Latin letters reads as an a), does not read back,
// or holds a hidden character; then the key itself. It is shown, never matched by.
func PictureSenderShown(key string) string {
	local, domain, isAddress := strings.Cut(key, "@")
	if !isAddress {
		domain, local = local, ""
	}
	shown, err := idna.Display.ToUnicode(domain)
	if err != nil || strings.ContainsFunc(shown, isHiddenRune) {
		return key
	}
	for label := range strings.SplitSeq(shown, ".") {
		if mixesScripts(label) {
			return key
		}
	}
	if isAddress {
		return local + "@" + shown
	}
	return shown
}

// mixesScripts is whether a label holds letters of more than one script (Common and Inherited,
// such as digits, hyphens and combining marks, count as none), the scripts Japanese, Korean and
// Chinese write together counting as one, as UTS 39's augmented script sets have them: Han with
// Hiragana and Katakana, Han with Hangul, Han with Bopomofo. A label in ASCII is Latin alone.
func mixesScripts(label string) bool {
	if isASCII(label) {
		return false
	}
	var seen []*unicode.RangeTable
	var last *unicode.RangeTable
	for _, r := range label {
		if r < utf8.RuneSelf {
			if ('a' <= r && r <= 'z') || ('A' <= r && r <= 'Z') {
				last = unicode.Latin
			} else {
				continue
			}
		} else if last == nil || !unicode.Is(last, r) {
			if unicode.In(r, unicode.Common, unicode.Inherited) {
				continue
			}
			if last = scriptOf(r); last == nil {
				return true
			}
		}
		if !slices.Contains(seen, last) {
			seen = append(seen, last)
		}
	}
	if len(seen) <= 1 {
		return false
	}
	for _, set := range cjkScriptSets {
		if !slices.ContainsFunc(seen, func(t *unicode.RangeTable) bool { return !slices.Contains(set, t) }) {
			return false
		}
	}
	return true
}

// cjkScriptSets are the scripts written together that count as one (UTS 39, augmented script sets).
var cjkScriptSets = [][]*unicode.RangeTable{
	{unicode.Han, unicode.Hiragana, unicode.Katakana},
	{unicode.Han, unicode.Hangul},
	{unicode.Han, unicode.Bopomofo},
}

// scriptTables are every script's table, the ones domains are mostly written in first, so a
// letter's script is found in a few looks.
var scriptTables = func() []*unicode.RangeTable {
	first := []*unicode.RangeTable{unicode.Latin, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul,
		unicode.Cyrillic, unicode.Greek, unicode.Arabic, unicode.Hebrew, unicode.Thai, unicode.Devanagari,
		unicode.Bopomofo}
	names := make([]string, 0, len(unicode.Scripts))
	for name := range unicode.Scripts {
		names = append(names, name)
	}
	slices.Sort(names)
	out := slices.Clone(first)
	for _, name := range names {
		if table := unicode.Scripts[name]; !slices.Contains(out, table) && table != unicode.Common && table != unicode.Inherited {
			out = append(out, table)
		}
	}
	return out
}()

// scriptOf is the script of a letter; nil for one in none.
func scriptOf(r rune) *unicode.RangeTable {
	for _, table := range scriptTables {
		if unicode.Is(table, r) {
			return table
		}
	}
	return nil
}

func isASCII(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// isHiddenRune is a character that shows as nothing or as a space, or steers how text around it
// shows: a space, a control, a format character (bidi overrides, zero-width joiners, the soft
// hyphen), a variation selector, another default-ignorable one (the Hangul fillers) or the blank
// Braille pattern. Each can make one address look like another.
func isHiddenRune(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) ||
		unicode.Is(unicode.Variation_Selector, r) || unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) ||
		r == '\u2800' || r == '\u3164' || r == '\uffa0' || r == '\u115f' || r == '\u1160'
}

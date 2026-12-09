// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/outwright/outwright-engine/adapters/mime"
)

func ids(list ...string) map[string]bool {
	m := map[string]bool{}
	for _, id := range list {
		m[id] = true
	}
	return m
}

func contentIDs(parts []mime.Attachment) []string {
	out := []string{}
	for _, p := range parts {
		out = append(out, p.ContentID)
	}
	return out
}

func part(id string) mime.Attachment {
	return mime.Attachment{Filename: "p.png", MIMEType: "image/png", ContentID: id, Inline: true}
}

var (
	droppedElement = regexp.MustCompile(`<(script|iframe|object|embed|form|base|meta|link|plaintext|xmp)[\s/>]`)
	anyTag         = regexp.MustCompile(`<(/?)([a-z0-9]+)[^>]*>`)
	openTag        = regexp.MustCompile(`<[a-z][^>]*>`)
	tagAttribute   = regexp.MustCompile(`\s([^\s="<>]+)(?:="([^"]*)")?`)
	numericRef     = regexp.MustCompile(`&#([xX][0-9a-fA-F]+|[0-9]+);?`)
	tagName        = regexp.MustCompile(`^<([a-z0-9]+)[\s/>]`)
)

// fetchesElsewhere is whether an address as a browser reads it names a picture other than the
// web's (http, https), the message's own parts or data.
func fetchesElsewhere(name, read string) bool {
	addresses := strings.Split(read, ",")
	if name == "srcset" {
		addresses = srcsetAddresses(read)
	}
	for _, c := range addresses {
		if c != "" && !strings.HasPrefix(c, "cid:") && !strings.HasPrefix(c, "data:image/") &&
			!strings.HasPrefix(c, "http://") && !strings.HasPrefix(c, "https://") {
			return true
		}
	}
	return false
}

// srcsetAddresses are the addresses a browser fetches of a srcset (HTML › parse a srcset
// attribute): each candidate's address runs to whitespace, trailing commas ending it and the
// candidate; else its descriptors run to a comma outside parentheses.
func srcsetAddresses(value string) []string {
	var out []string
	rest := value
	for {
		rest = strings.TrimLeft(rest, " \t\n\f\r,")
		if rest == "" {
			return out
		}
		end := strings.IndexAny(rest, " \t\n\f\r")
		if end < 0 {
			end = len(rest)
		}
		address := rest[:end]
		rest = rest[end:]
		out = append(out, strings.TrimRight(address, ","))
		if strings.HasSuffix(address, ",") {
			continue
		}
		inParens, i := false, 0
		for ; i < len(rest) && (inParens || rest[i] != ','); i++ {
			inParens = rest[i] == '(' || inParens && rest[i] != ')'
		}
		rest = rest[min(i+1, len(rest)):]
	}
}

// isBalanced is whether every element that isn't void is closed, in order, and none is closed
// that wasn't opened.
func isBalanced(html string) bool {
	var open []string
	for _, m := range anyTag.FindAllStringSubmatch(strings.ToLower(html), -1) {
		if voidElements[m[2]] {
			continue
		}
		if m[1] == "" {
			open = append(open, m[2])
		} else if len(open) == 0 || open[len(open)-1] != m[2] {
			return false
		} else {
			open = open[:len(open)-1]
		}
	}
	return len(open) == 0
}

// asABrowserReads is an attribute value as a browser reads it: references decoded (any digits,
// the semicolon optional), tabs and line breaks gone, lower-case.
func asABrowserReads(value string) string {
	text := value
	for name, c := range map[string]string{"&colon;": ":", "&tab;": "\t", "&newline;": "\n"} {
		text = regexp.MustCompile("(?i)"+regexp.QuoteMeta(name)).ReplaceAllString(text, c)
	}
	text = numericRef.ReplaceAllStringFunc(text, func(m string) string {
		digits := numericRef.FindStringSubmatch(m)[1]
		var n uint64
		var err error
		if digits[0] == 'x' || digits[0] == 'X' {
			n, err = strconv.ParseUint(digits[1:], 16, 32)
		} else {
			n, err = strconv.ParseUint(digits, 10, 32)
		}
		if err != nil {
			return ""
		}
		return string(rune(n))
	})
	return strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r < 0x20 {
			return -1
		}
		return r
	}, text))
}

// checkCleaned holds what the cleaner promises of any input: nothing that runs or fetches, every
// element closed inside, no script address however it is written.
func checkCleaned(t *testing.T, html string) {
	t.Helper()
	cleaned := strings.ToLower(clean(html, nil))
	if droppedElement.MatchString(cleaned) {
		t.Errorf("a dropped element in %q from %q", cleaned, html)
	}
	if !isBalanced(cleaned) {
		t.Errorf("unbalanced %q from %q", cleaned, html)
	}
	for _, tag := range openTag.FindAllString(cleaned, -1) {
		name := tagName.FindStringSubmatch(tag)
		if name == nil || !allowedElements[name[1]] {
			t.Errorf("element %q not allowed, from %q", tag, html)
			continue
		}
		for _, a := range tagAttribute.FindAllStringSubmatch(tag, -1) {
			// The signature's marker is the one id kept (lower-cased here as the whole tag is).
			marker := a[1] == "id" && a[2] == "signature" && name[1] == "div"
			if a[1] != "/" && !allowedAttributes[a[1]] && !marker {
				t.Errorf("attribute %q not allowed, from %q", a[1], html)
			}
			if read := asABrowserReads(a[2]); pictureAttributes[a[1]] && fetchesElsewhere(a[1], read) {
				t.Errorf("a picture from elsewhere %q from %q", a[2], html)
			}
			if read := asABrowserReads(a[2]); a[1] == "style" && strings.Contains(read, "url(file:") {
				t.Errorf("a style fetching %q from %q", a[2], html)
			}
			if strings.HasPrefix(a[1], "on") {
				t.Errorf("handler %q from %q", a[1], html)
			}
			if read := asABrowserReads(a[2]); strings.Contains(read, "javascript:") || strings.Contains(read, "vbscript:") {
				t.Errorf("script address %q from %q", a[2], html)
			}
		}
	}
}

// RichTextTests.cleaningArbitraryHTMLNeverLeavesAnythingThatRuns
func TestCleaningArbitraryHTMLNeverLeavesAnythingThatRuns(t *testing.T) {
	pieces := []string{
		"<", ">", "/", `"`, "'", "=", " ", "script", "SCRIPT", "iframe", "object", "embed", "form", "base",
		"meta", "link", "onload", "onClick", "href", "src", "srcset", "javascript:", "java\tscript:", "&#106;",
		"&#106", "&#x6A", "&#0000000000106;", "&colon;", "&Tab;", "vbscript:", "<!--", "-->", "<p>", "</p>",
		"body", "<b>", "x", "\x00", "é", "<a ", "style", "</blockquote>", "</div>", "<plaintext>", "<xmp>", "/>", "<div", "<table/>", "<embed>",
		"<img src=", "https://example.org/a.png", "cid:a@x", "url(", "background:", "<custom-el>", "<marquee>", "<video poster=",
		"id=", "data-x=", "class=", "srcset=", "image-set(",
		strings.Repeat(" ", 300),
	}
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	r := rand.New(rand.NewPCG(seed, seed))
	for range 2_000 {
		var b strings.Builder
		for range r.IntN(60) {
			b.WriteString(pieces[r.IntN(len(pieces))])
		}
		checkCleaned(t, b.String())
	}
	for range 500 {
		data := make([]byte, r.IntN(400))
		for i := range data {
			data[i] = byte(r.UintN(256))
		}
		_ = clean(string(data), nil)
	}
}

// RichTextTests.hiddenScriptAddressesAreDropped
func TestHiddenScriptAddressesAreDropped(t *testing.T) {
	hidden := []string{
		"&#0000000000106;avascript:alert(1)", "&#106avascript:alert(1)", "&#x6Aavascript:alert(1)",
		strings.Repeat(" ", 5_000) + "javascript:alert(1)", "javascript&colon;alert(1)",
		"JaVaScRiPt:alert(1)", "java&Tab;script:alert(1)",
	}
	for _, v := range hidden {
		cleaned := clean(`<a href="`+v+`">x</a><img srcset="a.png 1x, `+v+` 2x">`, nil)
		if strings.Contains(cleaned, "href") || strings.Contains(cleaned, "srcset") {
			t.Errorf("%q kept in %q", v, cleaned)
		}
	}
	kept := clean(`<a href="https://example.org/a?b=c">x</a><a href="mailto:bo@example.org">y</a>`+
		`<img src="cid:pic@example.org"><a href="page.html">z</a>`, nil)
	for _, v := range []string{"https://example.org/a?b=c", "mailto:bo@example.org", "cid:pic@example.org", "page.html"} {
		if !strings.Contains(kept, `"`+v+`"`) {
			t.Errorf("%q dropped from %q", v, kept)
		}
	}
	if strings.Contains(clean(`<img src="ftp://example.org/x.png">`, nil), "src") {
		t.Errorf("an ftp picture is kept")
	}
}

// An address that names a script anywhere in it goes, relative or not: nothing that reads as a
// script is left in a quote (the seed the property test found: a relative href with vbscript: in
// its path).
func TestAnAddressNamingAScriptAnywhereIsDropped(t *testing.T) {
	for _, v := range []string{"/onloadscriptvbscript:hrefformlink", "page/javascript:x", "?q=java&#115;cript:1", "#vbscript:"} {
		cleaned := clean(`<a href="`+v+`">x</a><img src="`+v+`"><img srcset="a.png 1x, `+v+` 2x">`, nil)
		if strings.Contains(cleaned, "href") || strings.Contains(cleaned, "src") {
			t.Errorf("%q kept in %q", v, cleaned)
		}
	}
}

// RichTextTests.theOriginalStaysInsideItsQuote
func TestTheOriginalStaysInsideItsQuote(t *testing.T) {
	for _, original := range []string{
		"<div><b>Hej</div></blockquote></div><p>x<plaintext>rest<xmp>y</xmp>",
		"<blockquote/>inner", "<b/>leak", `<a href="https://evil.example.org"/>linked`, "<table/>tbl",
	} {
		cleaned := clean(original, nil)
		low := strings.ToLower(cleaned)
		if strings.Contains(cleaned, "</blockquote></div>") || strings.Contains(low, "plaintext") || strings.Contains(low, "xmp") || !isBalanced(cleaned) {
			t.Errorf("%q from %q", cleaned, original)
		}
	}
}

// RichTextTests.aVoidElementLosesOnlyItsTag
func TestAVoidElementLosesOnlyItsTag(t *testing.T) {
	for _, tag := range []string{`<embed src="https://example.org/x.swf">`, `<frame src="x.html">`, "<embed/>"} {
		if got := clean("<p>a"+tag+"rest of the original</p>", nil); got != "<p>arest of the original</p>" {
			t.Errorf("%s: %q", tag, got)
		}
	}
}

// RichTextTests.dataPicturesOnlyWherePicturesGo
func TestDataPicturesOnlyWherePicturesGo(t *testing.T) {
	for _, html := range []string{`<a href="data:image/png;base64,AAAA">x</a>`, `<a href="data:image/svg+xml,<svg onload=alert(1)>">x</a>`} {
		if strings.Contains(clean(html, nil), "href") {
			t.Errorf("kept %q", html)
		}
	}
	for _, html := range []string{`<img src="data:image/svg+xml;base64,PHN2Zz4=">`, `<img src="DATA:IMAGE/SVG+XML,x">`} {
		if strings.Contains(clean(html, nil), "src") {
			t.Errorf("kept %q", html)
		}
	}
	if !strings.Contains(clean(`<img src="data:image/png;base64,AAAA">`, nil), `src="data:image/png`) {
		t.Errorf("a PNG picture is dropped")
	}
}

// RichTextTests.cssEscapesDontHideScriptInAStyle
func TestCSSEscapesDontHideScriptInAStyle(t *testing.T) {
	for _, style := range []string{
		`background:url(java\73 cript:alert(1))`, `width:expr\65 ssion(alert(1))`,
		`width:expre\ssion(alert(1))`, "-moz-binding:url(x.xml#y)", `background:url(vb\73 cript:x)`,
	} {
		if strings.Contains(clean(`<div style="`+style+`">x</div>`, nil), "style") {
			t.Errorf("kept %q", style)
		}
	}
	if !strings.Contains(clean(`<div style="color:red">x</div>`, nil), `style="color:red"`) {
		t.Errorf("a plain style is dropped")
	}
}

// RichTextTests.aPictureLeftOutGoesByItsExactID
func TestAPictureLeftOutGoesByItsExactID(t *testing.T) {
	html := `<p><img src="cid:small@example.org"> see cid:big@example.org here</p><p>next</p>` +
		`<p><img src="cid:big@example.org"><img src="cid:big@example.org.extra"></p>`
	cleaned := clean(html, ids("big@example.org"))
	want := `<p><img src="cid:small@example.org" /> see cid:big@example.org here</p><p>next</p>` +
		`<p><img src="cid:big@example.org.extra" /></p>`
	if cleaned != want {
		t.Errorf("got %q", cleaned)
	}
	parts := []mime.Attachment{part("small@example"), part("small@example.org"), part("big@example.org")}
	if got := contentIDs(shownBy(cleaned, parts)); !slices.Equal(got, []string{"small@example.org"}) {
		t.Errorf("shown %v", got)
	}
}

// RichTextTests.contentIDsAreReadAsABrowserReadsThem
func TestContentIDsAreReadAsABrowserReadsThem(t *testing.T) {
	cases := []struct{ html, id string }{
		{`<img src='cid:a"b@x'>`, `a"b@x`},
		{`<img src="cid:a&lt;b&gt;@x">`, "a<b>@x"},
		{`<img src="cid:a&apos;b@x">`, "a'b@x"},
		{`<img src="  cid:pic@x ">`, "pic@x"},
		{`<img src="cid:pic%40x">`, "pic@x"},
	}
	for _, c := range cases {
		if len(shownBy(clean(c.html, nil), []mime.Attachment{part(c.id)})) != 1 {
			t.Errorf("not shown: %s", c.html)
		}
		if got := clean(c.html, ids(c.id)); got != "" {
			t.Errorf("not dropped: %s → %q", c.html, got)
		}
	}
	if len(shownBy(clean(`<img src="cid:pic%4">`, nil), []mime.Attachment{part("pic%4")})) != 0 {
		t.Errorf("a broken escape shows a part")
	}
}

// RichTextTests.aPictureLeftOutGoesFromEveryPlaceItShows
func TestAPictureLeftOutGoesFromEveryPlaceItShows(t *testing.T) {
	html := `<table background="cid:big@x"><tr><td>t</td></tr></table>` +
		`<img srcset="cid:big@x 2x, cid:small@x 1x"><video poster="cid:big@x"></video>`
	cleaned := clean(html, ids("big@x"))
	if strings.Contains(cleaned, "big@x") || !strings.Contains(cleaned, "cid:small@x 1x") || !strings.Contains(cleaned, "<td>t</td>") {
		t.Errorf("got %q", cleaned)
	}
}

// RichTextTests.aPercentEscapeTakesOnlyHexDigits
func TestAPercentEscapeTakesOnlyHexDigits(t *testing.T) {
	if id, ok := contentID("cid:pic%40x"); !ok || id != "pic@x" {
		t.Errorf("got %q %v", id, ok)
	}
	for _, bad := range []string{"cid:pic%+1x", "cid:pic%-1x", "cid:pic% 1x", "cid:%ff", "pic@x"} {
		if id, ok := contentID(bad); ok {
			t.Errorf("%q read as %q", bad, id)
		}
	}
}

// RichTextTests.onlyPictureAttributesSendTheirPart
func TestOnlyPictureAttributesSendTheirPart(t *testing.T) {
	p := []mime.Attachment{part("x@y")}
	for _, html := range []string{`<img alt="cid:x@y">`, `<a title="cid:x@y">t</a>`, `<img data-src="cid:x@y">`} {
		if len(shownBy(clean(html, nil), p)) != 0 {
			t.Errorf("shown by %s", html)
		}
	}
	for _, html := range []string{`<img src="cid:x@y">`, `<td background="cid:x@y">t</td>`, `<img srcset="a.png 1x, cid:x@y 2x">`} {
		if len(shownBy(clean(html, nil), p)) != 1 {
			t.Errorf("not shown by %s", html)
		}
	}
}

// RichTextTests.aPictureLeftOutGoesFromAStyle
func TestAPictureLeftOutGoesFromAStyle(t *testing.T) {
	for _, style := range []string{"background:url(cid:big@x)", "background: url( 'cid:big@x' )", `background:URL(cid\3A big@x)`} {
		cleaned := clean(`<div style="`+style+`">t</div>`, ids("big@x"))
		if strings.Contains(cleaned, "big@x") || !strings.Contains(cleaned, ">t</div>") {
			t.Errorf("%s: %q", style, cleaned)
		}
	}
	if !strings.Contains(clean(`<div style="background:url(cid:small@x)">t</div>`, ids("big@x")), "cid:small@x") {
		t.Errorf("another picture's style is dropped")
	}
}

// RichTextTests.aPictureInAnImageSetGoesFromAStyle
func TestAPictureInAnImageSetGoesFromAStyle(t *testing.T) {
	found := styleContentIDs(`background:image-set("cid:a@x" 1x, url(cid:b@x) 2x); mask:-webkit-image-set('cid:c@x' 1x)`)
	slices.Sort(found)
	if !slices.Equal(found, []string{"a@x", "b@x", "c@x"}) {
		t.Errorf("found %v", found)
	}
	for _, style := range []string{"background:image-set('cid:big@x' 1x)", `background:-WEBKIT-image-set( 'cid\3A big@x' 2x)`} {
		if cleaned := clean(`<div style="`+style+`">t</div>`, ids("big@x")); strings.Contains(cleaned, "big@x") {
			t.Errorf("%s: %q", style, cleaned)
		}
	}
}

// RichTextTests.aPictureAStyleShowsIsSent
func TestAPictureAStyleShowsIsSent(t *testing.T) {
	p := []mime.Attachment{part("x@y")}
	for _, html := range []string{`<div style="background:url(cid:x@y)">t</div>`, `<td style="background:image-set('cid:x@y' 1x)">t</td>`} {
		if len(shownBy(clean(html, nil), p)) != 1 {
			t.Errorf("not shown by %s", html)
		}
	}
	if len(shownBy(clean(`<div style="color:red">cid:x@y</div>`, nil), p)) != 0 {
		t.Errorf("text shows a part")
	}
}

// RichTextTests.aSelfClosedSVGKeepsWhatFollows
func TestASelfClosedSVGKeepsWhatFollows(t *testing.T) {
	if got := clean("<p>a<svg/>after svg</p>", nil); got != "<p>aafter svg</p>" {
		t.Errorf("got %q", got)
	}
	if got := clean("<p>a<math />after math</p>", nil); got != "<p>aafter math</p>" {
		t.Errorf("got %q", got)
	}
	if strings.Contains(clean("<p>a<svg><script>x</script></svg>b</p>", nil), "script") {
		t.Errorf("a script inside an svg is kept")
	}
}

// A deeply nested original loses the tags past the cap and keeps its text.
func TestDeepNestingIsCapped(t *testing.T) {
	html := strings.Repeat("<div>", 10_000) + "deep" + strings.Repeat("</div>", 10_000)
	cleaned := clean(html, nil)
	if strings.Count(cleaned, "<div>") != maxDepth || !strings.Contains(cleaned, "deep") || !isBalanced(cleaned) {
		t.Errorf("%d divs", strings.Count(cleaned, "<div>"))
	}
}

// The quote's header and date in the request's language, as the app writes them.
func TestTheQuotedDateFollowsTheLocale(t *testing.T) {
	stockholm, err := time.LoadLocation("Europe/Stockholm")
	if err != nil {
		t.Skip("no zone data")
	}
	cases := []struct {
		unix   int64
		locale string
		want   string
	}{
		{1_800_000_000, "en", "Friday, January 15, 2027 at 9:00\u202fAM"},
		{1_800_050_000, "en-US", "Friday, January 15, 2027 at 10:53\u202fPM"},
		{1_790_000_000, "", "Monday, September 21, 2026 at 4:13\u202fPM"},
		{1_800_000_000, "sv", "fredag 15 januari 2027 9:00"},
		{1_800_050_000, "sv_SE", "fredag 15 januari 2027 22:53"},
		{1_790_000_000, "sv-SE", "måndag 21 september 2026 16:13"},
		{1_789_941_600, "en", "Monday, September 21, 2026 at 12:00\u202fAM"},
		{1_789_984_800, "en", "Monday, September 21, 2026 at 12:00\u202fPM"},
		{1_789_941_600, "sv", "måndag 21 september 2026 0:00"},
		{1_800_000_000, "en-GB", "Friday 15 January 2027 at 09:00"},
		{1_800_050_000, "en_GB", "Friday 15 January 2027 at 22:53"},
		{1_789_941_600, "en-IE", "Monday 21 September 2026 at 00:00"},
		{1_790_000_000, "en-AU", "Monday 21 September 2026 at 16:13"},
		{1_790_000_000, "en-NZ", "Monday 21 September 2026 at 16:13"},
		{1_790_000_000, "en-IN", "Monday 21 September 2026 at 16:13"},
		{1_790_000_000, "en-ZA", "Monday 21 September 2026 at 16:13"},
		{1_790_000_000, "en-US-POSIX", "Monday, September 21, 2026 at 4:13\u202fPM"},
	}
	for _, c := range cases {
		if got := labelsFor(c.locale).date(time.Unix(c.unix, 0).In(stockholm)); got != c.want {
			t.Errorf("%s %d: %q, want %q", c.locale, c.unix, got, c.want)
		}
	}
}

// QuotedOriginal.plain: under a line, the header, and the original in "> " lines.
func TestTheTextQuote(t *testing.T) {
	q := quotation{header: []string{"From: bo@example.org", "Subject: Hej"}, text: "Rad ett\n\nRad tre"}
	want := "\n\n________________________________\nFrom: bo@example.org\nSubject: Hej\n\n> Rad ett\n>\n> Rad tre"
	if got := q.plain(); got != want {
		t.Errorf("got %q", got)
	}
}

// An element the quote does not know loses its tag, what it holds kept as text and the elements
// it may hold.
func TestAnUnknownElementLosesItsTag(t *testing.T) {
	for html, want := range map[string]string{
		"<p>a<custom-el>b</custom-el>c</p>":                      "<p>abc</p>",
		"<marquee>moving</marquee>":                              "moving",
		`<video poster="cid:a@x"><b>fallback</b></video>`:        "<b>fallback</b>",
		"<o:p>word</o:p><details><summary>s</summary></details>": "word<details><summary>s</summary></details>",
	} {
		if got := clean(html, nil); got != want {
			t.Errorf("%s: %q", html, got)
		}
	}
}

// An attribute the quote does not know goes; those that lay mail out stay.
func TestAnUnknownAttributeIsNotQuoted(t *testing.T) {
	got := clean(`<p id="outwright-quote" class="MsoNormal" data-x="y" xmlns:o="urn:x" align="center" dir="rtl">t</p>`, nil)
	if got != `<p align="center" dir="rtl">t</p>` {
		t.Errorf("got %q", got)
	}
}

// The signature's marker, id="Signature" on a div (Outlook's), is the one id the owner's own part keeps: a
// draft opened again still has it. Any other id, or the marker on another element, goes.
func TestTheCleanerKeepsOnlyTheSignaturesID(t *testing.T) {
	got := cleanOwn(`<div id="Signature">a</div><div id="x">b</div><p id="Signature">c</p>`)
	if got != `<div id="Signature">a</div><div>b</div><p>c</p>` {
		t.Errorf("got %q", got)
	}
}

// A quote keeps the original's pictures from the web (http and https), as it keeps its own parts
// and data pictures: the recipient's client decides whether to fetch them, and the app fetches
// nothing unasked. A picture of any other kind goes.
func TestAQuoteKeepsOnlyWebAndOwnPictures(t *testing.T) {
	for _, html := range []string{
		`<img src="https://example.org/a.png">`, `<img src="http://example.org/a.png">`, `<img src="h&#116;tps://example.org/a.png">`,
		`<img srcset="https://example.org/a.png 1x, https://example.org/b.png 2x">`, `<td background="https://example.org/bg.png">t</td>`,
		`<img src="cid:x@y">`, `<img src="data:image/png;base64,AAAA">`,
	} {
		if cleaned := clean(html, nil); !strings.Contains(cleaned, "src") && !strings.Contains(cleaned, "background") {
			t.Errorf("dropped %s: %q", html, cleaned)
		}
	}
	for _, html := range []string{
		`<img src="file:///etc/a.png">`, `<img src="ftp://example.org/a.png">`, `<img src="a.png">`, `<img src="//example.org/a.png">`,
		`<img src="data:image/svg+xml;base64,PHN2Zz4=">`, `<img src="mailto:bo@example.org">`, `<td background="file:///x.png">t</td>`,
	} {
		if cleaned := clean(html, nil); strings.Contains(cleaned, "src") || strings.Contains(cleaned, "background") {
			t.Errorf("kept %s: %q", html, cleaned)
		}
	}
	cleaned := clean(`<img srcset="file:///a.png 1x, cid:x@y 2x, https://example.org/b.png 3x">`, nil)
	if strings.Contains(cleaned, "file:") || !strings.Contains(cleaned, "https://example.org/b.png") ||
		len(shownBy(cleaned, []mime.Attachment{part("x@y")})) != 1 {
		t.Errorf("a srcset: %q", cleaned)
	}
}

// A quoted style may show pictures from the web, the message's own and data pictures; a style
// that fetches any other kind is not quoted.
func TestAQuotedStyleFetchesOnlyWebAndOwnPictures(t *testing.T) {
	for _, style := range []string{
		"background:url(file:///bg.png)", "background:url('//example.org/bg.png')", "background:url(bg.png)",
		`background:url(fi\6c e:///bg.png)`, `background:image-set('ftp://example.org/a.png' 1x)`,
		"background:url(data:image/svg+xml;base64,PHN2Zz4=)",
	} {
		if cleaned := clean(`<div style="`+style+`">t</div>`, nil); strings.Contains(cleaned, "style") {
			t.Errorf("kept %q: %q", style, cleaned)
		}
	}
	for _, style := range []string{
		"color:red;font-family:'Times New Roman'", "background:url(cid:x@y)", "background:url(data:image/png;base64,AAAA)",
		"background:url(https://example.org/bg.png)", `background:u\72l(http://example.org/bg.png)`,
		"background:image-set('https://example.org/a.png' 1x)", "background:url(&quot;https://example.org/bg.png&quot;)",
	} {
		if cleaned := clean(`<div style="`+style+`">t</div>`, nil); !strings.Contains(cleaned, "style") {
			t.Errorf("dropped %q", style)
		}
	}
}

// What the owner wrote is cleaned as a quote is: its pictures from the web stay, an unknown
// element loses its tag.
func TestTheOwnersWebPicturesStay(t *testing.T) {
	own := clean(`<p><img src="https://example.org/a.png"><span style="background:url(https://example.org/bg.png)">t</span></p>`, nil)
	if !strings.Contains(own, `src="https://example.org/a.png"`) || !strings.Contains(own, "url(https://example.org/bg.png)") {
		t.Errorf("got %q", own)
	}
	if strings.Contains(clean(`<p onclick="x()"><custom-el>t</custom-el></p>`, nil), "custom-el") {
		t.Error("an unknown element in the owner's HTML")
	}
}

// Cleaning what was cleaned changes nothing: a draft's quote is cleaned again.
func TestCleaningTwiceIsCleaningOnce(t *testing.T) {
	for _, html := range []string{
		`<p align="center" style="color:red">a<img src="cid:x@y"><img srcset="cid:x@y 1x, https://example.org/a.png 2x"></p>`,
		`<table border="1"><tr><td colspan="2" background="cid:b@y">t</td></tr></table><a href="https://example.org/?a=1&amp;b=2">l</a>`,
	} {
		once := clean(html, nil)
		if twice := clean(once, nil); twice != once {
			t.Errorf("%q then %q", once, twice)
		}
	}
}

// A srcset is read as a browser reads it (HTML › srcset): an address runs to whitespace, so a
// data: picture's comma is part of it, and a candidate stays or goes whole.
func TestASrcsetDataPictureStaysWhole(t *testing.T) {
	data := "data:image/png;base64,AAAA"
	cleaned := clean(`<img srcset="`+data+` 2x, file:///a.png 1x, https://example.org/b.png 3x">`, nil)
	if !strings.Contains(cleaned, data+" 2x") || strings.Contains(cleaned, "file:") || !strings.Contains(cleaned, "https://example.org/b.png 3x") {
		t.Errorf("kept %q", cleaned)
	}
	cleaned = clean(`<img srcset="cid:x@y 1x, `+data+` 2x">`, map[string]bool{"x@y": true})
	if !strings.Contains(cleaned, data+" 2x") || strings.Contains(cleaned, "cid:") {
		t.Errorf("without the dropped picture %q", cleaned)
	}
	cleaned = clean(`<img srcset="`+data+` 2x, cid:x@y 1x">`, map[string]bool{"x@y": true})
	if !strings.Contains(cleaned, data+" 2x") || strings.Contains(cleaned, "cid:") {
		t.Errorf("without the dropped picture %q", cleaned)
	}
}

// The signature's marker stays only in the owner's own part: a quote never carries it, so the
// compose screen finds the owner's signature and not the original's.
func TestAQuoteNeverCarriesTheSignaturesMarker(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "Anna A")
	id := b.add(anna, htmlMail(t, `<p>Hej Anna</p><div id="Signature"><p>Bo B</p></div>`), true)
	d := compose(t, b, Request{Kind: KindReply, From: id, HTML: `<p>Svar</p>`})
	html := parsed(t, d).HTMLBody
	quote := strings.Index(html, quoteMarker)
	if quote < 0 {
		t.Fatalf("no quote in %q", html)
	}
	if n := strings.Count(html, `id="Signature"`); n != 1 || strings.Contains(html[quote:], `id="Signature"`) {
		t.Errorf("%d markers, the quote's: %q", n, html[quote:])
	}
	// The draft opened again: its own part keeps the marker, the quote split off has none.
	draft := b.add(anna, d.Raw, true)
	again := compose(t, b, Request{Kind: KindDraft, From: draft})
	if strings.Count(again.Start.HTML, `id="Signature"`) != 1 {
		t.Errorf("own part %q", again.Start.HTML)
	}
	if html := parsed(t, compose(t, b, Request{Kind: KindDraft, From: draft, HTML: again.Start.HTML, Whole: true})).HTMLBody; strings.Count(html, `id="Signature"`) != 1 {
		t.Errorf("written again %q", html)
	}
}

// cleanSeeds are FuzzClean's seeds, run as unit cases by TestCleanSeeds.
func cleanSeeds(_ testing.TB, add func(html string)) {
	for _, seed := range []string{"<p onclick=x>a</p>", `<a href="java&#x09;script:x">`, "<b/><svg/>", "<!--", "<div style=\"background:url(cid:a)\">",
		`<img srcset="data:image/png;base64,AAAA 2x, cid:a (x,y) 1x,, java&Tab;script:x 3x">`} {
		add(seed)
	}
}

func TestCleanSeeds(t *testing.T) {
	cleanSeeds(t, func(html string) { checkClean(t, html) })
}

func checkClean(t *testing.T, html string) {
	checkCleaned(t, html)
	_ = shownBy(clean(html, nil), []mime.Attachment{part("a")})
}

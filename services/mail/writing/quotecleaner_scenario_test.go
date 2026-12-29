// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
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
	// Only a srcset holds more than one address: a comma in any other is part of it.
	addresses := []string{read}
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

// cleanSeeds are FuzzClean's seeds, run as unit cases by TestCleanSeeds.
func cleanSeeds(_ testing.TB, add func(html string)) {
	for _, seed := range []string{"<p onclick=x>a</p>", `<a href="java&#x09;script:x">`, "<b/><svg/>", "<!--", "<div style=\"background:url(cid:a)\">",
		`<img srcset="data:image/png;base64,AAAA 2x, cid:a (x,y) 1x,, java&Tab;script:x 3x">`,
		"<img src=cid:,0>"} {
		add(seed)
	}
}

func checkClean(t *testing.T, html string) {
	checkCleaned(t, html)
	_ = shownBy(clean(html, nil), []mime.Attachment{part("a")})
}

// TestCleaningQuotedHTML runs the quote cleaner over one series of hostile and ordinary originals:
// pure functions, no store.
func TestCleaningQuotedHTML(t *testing.T) {
	if !t.Run("hostile input leaves nothing that runs or fetches", func(t *testing.T) {
		cleanSeeds(t, func(html string) { checkClean(t, html) })
		for _, html := range []string{
			"<script>x()</script><p onclick=x>a</p>", `<iframe src="https://example.org"></iframe><object data=x><embed src=y>`,
			`<form action="x"><base href="https://evil.example.org"><meta http-equiv=refresh><link rel=stylesheet href=x>`,
			`<a href="java&#x09;script:x">x</a><a href="&#106avascript:x">y</a>`, `<img srcset="a.png 1x, javascript:x 2x"><img src="vbscript:x">`,
			"<plaintext>rest<xmp>y</xmp>", "<custom-el><marquee>x</marquee></custom-el>", "<!--<p>x", "<p \x00 onload=x>é</p>",
		} {
			checkCleaned(t, html)
		}
		hidden := []string{
			"&#0000000000106;avascript:alert(1)", "&#106avascript:alert(1)", "&#x6Aavascript:alert(1)",
			strings.Repeat(" ", 5_000) + "javascript:alert(1)", "javascript&colon;alert(1)",
			"JaVaScRiPt:alert(1)", "java&Tab;script:alert(1)",
			"/onloadscriptvbscript:hrefformlink", "page/javascript:x", "?q=java&#115;cript:1", "#vbscript:",
		}
		for _, v := range hidden {
			cleaned := clean(`<a href="`+v+`">x</a><img src="`+v+`"><img srcset="a.png 1x, `+v+` 2x">`, nil)
			if strings.Contains(cleaned, "href") || strings.Contains(cleaned, "srcset") || strings.Contains(cleaned, "src=") {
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
	}) {
		return
	}

	if !t.Run("the original stays inside its quote, elements and attributes it does not know lose their tag", func(t *testing.T) {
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
		for _, tag := range []string{`<embed src="https://example.org/x.swf">`, `<frame src="x.html">`, "<embed/>"} {
			if got := clean("<p>a"+tag+"rest of the original</p>", nil); got != "<p>arest of the original</p>" {
				t.Errorf("%s: %q", tag, got)
			}
		}
		for html, want := range map[string]string{
			"<p>a<svg/>after svg</p>":                                "<p>aafter svg</p>",
			"<p>a<math />after math</p>":                             "<p>aafter math</p>",
			"<p>a<custom-el>b</custom-el>c</p>":                      "<p>abc</p>",
			"<marquee>moving</marquee>":                              "moving",
			`<video poster="cid:a@x"><b>fallback</b></video>`:        "<b>fallback</b>",
			"<o:p>word</o:p><details><summary>s</summary></details>": "word<details><summary>s</summary></details>",
			`<p id="outwright-quote" class="MsoNormal" data-x="y" xmlns:o="urn:x" align="center" dir="rtl">t</p>`: `<p align="center" dir="rtl">t</p>`,
		} {
			if got := clean(html, nil); got != want {
				t.Errorf("%s: %q, want %q", html, got, want)
			}
		}
		if strings.Contains(clean("<p>a<svg><script>x</script></svg>b</p>", nil), "script") {
			t.Errorf("a script inside an svg is kept")
		}
		deep := clean(strings.Repeat("<div>", 10_000)+"deep"+strings.Repeat("</div>", 10_000), nil)
		if strings.Count(deep, "<div>") != maxDepth || !strings.Contains(deep, "deep") || !isBalanced(deep) {
			t.Errorf("%d divs", strings.Count(deep, "<div>"))
		}
		if got := cleanOwn(`<div id="Signature">a</div><div id="x">b</div><p id="Signature">c</p>`); got != `<div id="Signature">a</div><div>b</div><p>c</p>` {
			t.Errorf("the signature's id: %q", got)
		}
		own := clean(`<p><img src="https://example.org/a.png"><span style="background:url(https://example.org/bg.png)">t</span></p>`, nil)
		if !strings.Contains(own, `src="https://example.org/a.png"`) || !strings.Contains(own, "url(https://example.org/bg.png)") {
			t.Errorf("the owner's web pictures: %q", own)
		}
		if strings.Contains(clean(`<p onclick="x()"><custom-el>t</custom-el></p>`, nil), "custom-el") {
			t.Error("an unknown element in the owner's HTML")
		}
		for _, html := range []string{
			`<p align="center" style="color:red">a<img src="cid:x@y"><img srcset="cid:x@y 1x, https://example.org/a.png 2x"></p>`,
			`<table border="1"><tr><td colspan="2" background="cid:b@y">t</td></tr></table><a href="https://example.org/?a=1&amp;b=2">l</a>`,
		} {
			once := clean(html, nil)
			if twice := clean(once, nil); twice != once {
				t.Errorf("%q then %q", once, twice)
			}
		}
	}) {
		return
	}

	if !t.Run("a quote keeps only web and own pictures", func(t *testing.T) {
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
			`<img src="data:image/svg+xml;base64,PHN2Zz4=">`, `<img src="DATA:IMAGE/SVG+XML,x">`, `<img src="mailto:bo@example.org">`,
			`<td background="file:///x.png">t</td>`, `<a href="data:image/png;base64,AAAA">x</a>`, `<a href="data:image/svg+xml,<svg onload=alert(1)>">x</a>`,
		} {
			if cleaned := clean(html, nil); strings.Contains(cleaned, "src") || strings.Contains(cleaned, "background") || strings.Contains(cleaned, "href") {
				t.Errorf("kept %s: %q", html, cleaned)
			}
		}
		cleaned := clean(`<img srcset="file:///a.png 1x, cid:x@y 2x, https://example.org/b.png 3x">`, nil)
		if strings.Contains(cleaned, "file:") || !strings.Contains(cleaned, "https://example.org/b.png") ||
			len(shownBy(cleaned, []mime.Attachment{part("x@y")})) != 1 {
			t.Errorf("a srcset: %q", cleaned)
		}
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
		if !strings.Contains(clean(`<img src="data:image/png;base64,AAAA">`, nil), `src="data:image/png`) {
			t.Errorf("a PNG picture is dropped")
		}
		data := "data:image/png;base64,AAAA"
		cleaned = clean(`<img srcset="`+data+` 2x, file:///a.png 1x, https://example.org/b.png 3x">`, nil)
		if !strings.Contains(cleaned, data+" 2x") || strings.Contains(cleaned, "file:") || !strings.Contains(cleaned, "https://example.org/b.png 3x") {
			t.Errorf("kept %q", cleaned)
		}
		for _, set := range []string{`cid:x@y 1x, ` + data + ` 2x`, data + ` 2x, cid:x@y 1x`} {
			cleaned = clean(`<img srcset="`+set+`">`, map[string]bool{"x@y": true})
			if !strings.Contains(cleaned, data+" 2x") || strings.Contains(cleaned, "cid:") {
				t.Errorf("without the dropped picture %q", cleaned)
			}
		}
	}) {
		return
	}

	if !t.Run("a picture left out goes by its exact id, from every place it shows", func(t *testing.T) {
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
		cleaned = clean(`<table background="cid:big@x"><tr><td>t</td></tr></table>`+
			`<img srcset="cid:big@x 2x, cid:small@x 1x"><video poster="cid:big@x"></video>`, ids("big@x"))
		if strings.Contains(cleaned, "big@x") || !strings.Contains(cleaned, "cid:small@x 1x") || !strings.Contains(cleaned, "<td>t</td>") {
			t.Errorf("every place: %q", cleaned)
		}
		for _, style := range []string{"background:url(cid:big@x)", "background: url( 'cid:big@x' )", `background:URL(cid\3A big@x)`,
			"background:image-set('cid:big@x' 1x)", `background:-WEBKIT-image-set( 'cid\3A big@x' 2x)`} {
			cleaned := clean(`<div style="`+style+`">t</div>`, ids("big@x"))
			if strings.Contains(cleaned, "big@x") || !strings.Contains(cleaned, ">t</div>") {
				t.Errorf("%s: %q", style, cleaned)
			}
		}
		if !strings.Contains(clean(`<div style="background:url(cid:small@x)">t</div>`, ids("big@x")), "cid:small@x") {
			t.Errorf("another picture's style is dropped")
		}
		found := styleContentIDs(`background:image-set("cid:a@x" 1x, url(cid:b@x) 2x); mask:-webkit-image-set('cid:c@x' 1x)`)
		slices.Sort(found)
		if !slices.Equal(found, []string{"a@x", "b@x", "c@x"}) {
			t.Errorf("found %v", found)
		}
	}) {
		return
	}

	if !t.Run("content ids are read as a browser reads them, only picture attributes send their part", func(t *testing.T) {
		for _, c := range []struct{ html, id string }{
			{`<img src='cid:a"b@x'>`, `a"b@x`}, {`<img src="cid:a&lt;b&gt;@x">`, "a<b>@x"}, {`<img src="cid:a&apos;b@x">`, "a'b@x"},
			{`<img src="  cid:pic@x ">`, "pic@x"}, {`<img src="cid:pic%40x">`, "pic@x"},
		} {
			if len(shownBy(clean(c.html, nil), []mime.Attachment{part(c.id)})) != 1 {
				t.Errorf("not shown: %s", c.html)
			}
			if got := clean(c.html, ids(c.id)); got != "" {
				t.Errorf("not dropped: %s -> %q", c.html, got)
			}
		}
		if len(shownBy(clean(`<img src="cid:pic%4">`, nil), []mime.Attachment{part("pic%4")})) != 0 {
			t.Errorf("a broken escape shows a part")
		}
		if id, ok := contentID("cid:pic%40x"); !ok || id != "pic@x" {
			t.Errorf("got %q %v", id, ok)
		}
		for _, bad := range []string{"cid:pic%+1x", "cid:pic%-1x", "cid:pic% 1x", "cid:%ff", "pic@x"} {
			if id, ok := contentID(bad); ok {
				t.Errorf("%q read as %q", bad, id)
			}
		}
		p := []mime.Attachment{part("x@y")}
		for _, html := range []string{`<img alt="cid:x@y">`, `<a title="cid:x@y">t</a>`, `<img data-src="cid:x@y">`, `<div style="color:red">cid:x@y</div>`} {
			if len(shownBy(clean(html, nil), p)) != 0 {
				t.Errorf("shown by %s", html)
			}
		}
		for _, html := range []string{
			`<img src="cid:x@y">`, `<td background="cid:x@y">t</td>`, `<img srcset="a.png 1x, cid:x@y 2x">`,
			`<div style="background:url(cid:x@y)">t</div>`, `<td style="background:image-set('cid:x@y' 1x)">t</td>`,
		} {
			if len(shownBy(clean(html, nil), p)) != 1 {
				t.Errorf("not shown by %s", html)
			}
		}
	}) {
		return
	}

	t.Run("the text quote and the date in the request's language", func(t *testing.T) {
		q := quotation{header: []string{"From: bo@example.org", "Subject: Hej"}, text: "Rad ett\n\nRad tre"}
		want := "\n\n________________________________\nFrom: bo@example.org\nSubject: Hej\n\n> Rad ett\n>\n> Rad tre"
		if got := q.plain(); got != want {
			t.Errorf("got %q", got)
		}
		stockholm, err := time.LoadLocation("Europe/Stockholm")
		if err != nil {
			t.Skip("no zone data")
		}
		for _, c := range []struct {
			unix   int64
			locale string
			want   string
		}{
			{1_800_000_000, "en", "Friday, January 15, 2027 at 9:00\u202fAM"},
			{1_790_000_000, "", "Monday, September 21, 2026 at 4:13\u202fPM"},
			{1_800_050_000, "sv_SE", "fredag 15 januari 2027 22:53"},
			{1_789_941_600, "sv", "måndag 21 september 2026 0:00"},
			{1_789_984_800, "en", "Monday, September 21, 2026 at 12:00\u202fPM"},
			{1_800_050_000, "en_GB", "Friday 15 January 2027 at 22:53"},
			{1_790_000_000, "en-AU", "Monday 21 September 2026 at 16:13"},
			{1_790_000_000, "en-US-POSIX", "Monday, September 21, 2026 at 4:13\u202fPM"},
		} {
			if got := labelsFor(c.locale).date(time.Unix(c.unix, 0).In(stockholm)); got != c.want {
				t.Errorf("%s %d: %q, want %q", c.locale, c.unix, got, c.want)
			}
		}
	})
}

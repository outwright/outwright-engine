// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"bytes"
	"fmt"
	"runtime"
	"testing"
)

// worstDashMessage is a message within the limits whose body is nested multiparts as deep as
// allowed, around a body of nothing but lines starting with "--": every one a boundary candidate
// for every container.
func worstDashMessage(l Limits) []byte {
	var b bytes.Buffer
	b.WriteString("From: a@example.org\r\nContent-Type: multipart/mixed; boundary=b0\r\n\r\n")
	for i := 1; i < l.Depth; i++ {
		fmt.Fprintf(&b, "--b%d\r\nContent-Type: multipart/mixed; boundary=b%d\r\n\r\n", i-1, i)
	}
	fmt.Fprintf(&b, "--b%d\r\nContent-Type: text/plain\r\n\r\n", l.Depth-1)
	line := []byte("--x\n")
	for b.Len()+len(line) < l.MessageBytes-1024 {
		b.Write(line)
	}
	return b.Bytes()
}

// steps is the steps f took, by loop.
func steps(t *testing.T, f func()) map[string]int {
	t.Helper()
	counts := map[string]int{}
	countWork = func(loop string, n int) { counts[loop] += n }
	t.Cleanup(func() { countWork = nil })
	f()
	countWork = nil
	return counts
}

// stepMargin is how much more than one pass over its input a loop may take.
const stepMargin = 1.5

// atMostOnePass checks that a loop took no more than one pass's steps, within the margin, and
// took some.
func atMostOnePass(t *testing.T, counts map[string]int, loop string, linear int) {
	t.Helper()
	if n := counts[loop]; n == 0 || float64(n) > stepMargin*float64(linear) {
		t.Errorf("%s took %d steps, one pass is %d", loop, n, linear)
	}
}

// indexedBytes is how far one pass collecting the first limit lines that start with "--" reads.
func indexedBytes(msg []byte, limit int) int {
	seen := 0
	for at := 0; at < len(msg); {
		line, _, _ := bytes.Cut(msg[at:], []byte("\n"))
		if bytes.HasPrefix(line, []byte("--")) {
			if seen == limit {
				return at
			}
			seen++
		}
		at += len(line) + 1
	}
	return len(msg)
}

// candidateSteps is the steps of looking at n boundary candidates for a delimiter: one for each,
// and one for each byte of the delimiter compared.
func candidateSteps(n int, delimiter string) int {
	return n * (1 + len(delimiter))
}

// The worst case of many dash lines is linear and small: the reviewer's shape (a 64 MiB body of
// dash lines) is indexed in one pass as far as the index's cap, the outer multipart looks at each
// line indexed once, and it allocates a fraction of its own size.
func TestManyDashLinesParseInBoundedTimeAndMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 64 MiB message")
	}
	l := DefaultLimits()
	msg := worstDashMessage(l)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, _ = Parse(msg, l)
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	if allocated > uint64(len(msg)) {
		t.Errorf("allocated %d MiB for a %d MiB message", allocated>>20, len(msg)>>20)
	}
	counts := steps(t, func() { _, _ = Parse(msg, l) })
	atMostOnePass(t, counts, "dash", indexedBytes(msg, maxDashLines))
	atMostOnePass(t, counts, "candidate", candidateSteps(maxDashLines+1, "--b0"))
}

// Just under the index's cap, nested as deep as allowed: the whole message is indexed in one pass
// and the multiparts together look at no more than maxCandidates candidates, so this too is quick.
func TestDashLinesUnderTheCapNestedDeepAreBounded(t *testing.T) {
	l := DefaultLimits()
	l.MessageBytes = 4*maxDashLines - 64<<10
	msg := worstDashMessage(l)
	counts := steps(t, func() { _, _ = Parse(msg, l) })
	atMostOnePass(t, counts, "dash", len(msg))
	atMostOnePass(t, counts, "candidate", candidateSteps(maxCandidates, fmt.Sprintf("--b%d", l.Depth-1)))
}

// A multipart that ends before the index's cap is read whole, whatever follows it.
func TestAMultipartBeforeTheCapIsRead(t *testing.T) {
	var b bytes.Buffer
	b.WriteString("From: a@example.org\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n")
	b.WriteString("--b\r\nContent-Type: text/plain\r\n\r\nhello\r\n--b--\r\n")
	for range maxDashLines + 1 {
		b.WriteString("--x\n")
	}
	m, err := Parse(b.Bytes(), DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if m.TextBody != "hello" {
		t.Errorf("text %q", m.TextBody)
	}
}

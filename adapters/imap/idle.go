// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"
	"errors"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
)

// IDLE (RFC 2177): waiting for the selected folder to change.

// idleStage is where the IDLE of the current generation is.
type idleStage int

const (
	idleEnded idleStage = iota
	// idleStarting: IDLE is sent and the server's `+` has not come.
	idleStarting
	// idleWaiting: the server is idling; DONE has not been sent.
	idleWaiting
	// idleEnding: DONE is sent; the server's answer has not come.
	idleEnding
)

// idleCancelGrace is what a server has after a cancel: to start the IDLE, and to end it after
// DONE.
const idleCancelGrace = 2 * time.Second

// idleBudget is what one IDLE may still take: the time until its deadline and the bytes left
// under the cap a command's responses have.
type idleBudget struct {
	deadline time.Time
	bytes    int
}

// Idle waits up to timeout for the selected folder to change; true when it did. Without IDLE on
// the server it waits out timeout and asks with NOOP. When ctx ends the wait ends at once (DONE
// is sent, or the wait for the connection is given up), and the answer is false unless a change
// came first. After a cancel the server has two seconds to start the IDLE (its `+`) and two more
// to end it after DONE; a DONE sent for a change or the timeout gets the usual wait for an
// answer. A server that misses one has the connection closed (it can't be brought back in step
// without the server) and the wait fails. Idle never leaves the connection mid-IDLE.
//
// While a NOTIFY watches other folders (Notify), what the server tells of them ends the wait too,
// and counts as a change; Notified gives what it told.
func (c *Client) Idle(ctx context.Context, timeout time.Duration) (bool, error) {
	got, err := c.idle(ctx, timeout)
	return got.selected || got.notified, err
}

// IdleWatch is Idle answering whether the selected folder changed: a wait ended by NOTIFY's news
// of another folder answers false, and Notified gives the news.
func (c *Client) IdleWatch(ctx context.Context, timeout time.Duration) (bool, error) {
	got, err := c.idle(ctx, timeout)
	return got.selected, err
}

// idled is what ended a wait: a change to the selected folder, news of another (NOTIFY), or both.
type idled struct{ selected, notified bool }

func (i idled) any() bool { return i.selected || i.notified }

// note adds what r says.
func (c *Client) note(i *idled, r response) {
	i.selected = i.selected || isChange(r)
	i.notified = i.notified || c.isNotification(r)
}

func (c *Client) idle(ctx context.Context, timeout time.Duration) (idled, error) {
	var got idled
	err := c.performOn(ctx, false, func() (err error) {
		if !c.has("IDLE") {
			due := make(chan struct{})
			stop := c.after(timeout, func() { close(due) })
			defer stop()
			select {
			case <-due:
			case <-ctx.Done():
				return nil
			}
			done, err := c.run(word("NOOP"))
			if err == nil {
				for _, r := range done.untagged {
					c.note(&got, r)
				}
			}
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		got, err = c.idleSession(ctx, timeout)
		return err
	})
	var e *Error
	if errors.As(err, &e) && e.Kind == KindCancelled {
		return idled{}, nil
	}
	return got, err
}

func (c *Client) idleSession(ctx context.Context, timeout time.Duration) (idled, error) {
	c.idleMu.Lock()
	c.idleGen++
	gen := c.idleGen
	c.idleStage = idleStarting
	c.idleMu.Unlock()
	defer func() {
		c.idleMu.Lock()
		c.idleStage = idleEnded
		c.idleMu.Unlock()
	}()
	// The cancel is for this IDLE only: by the time it runs, another may have begun.
	stop := context.AfterFunc(ctx, func() { c.cancelIdle(gen) })
	defer stop()

	tag := c.nextTag()
	budget := idleBudget{deadline: time.Now().Add(c.timing.response)}
	if err := c.write([]byte(tag + " IDLE\r\n")); err != nil {
		return idled{}, err
	}
	changed, err := c.idleStarted(tag, gen, &budget)
	if err != nil {
		return idled{}, err
	}
	c.idleMu.Lock()
	c.idleStage = idleWaiting
	c.idleMu.Unlock()
	budget.deadline = time.Now().Add(timeout + c.timing.idleGrace)
	if cancelled := ctx.Err() != nil; changed.any() || cancelled {
		wait := c.timing.perRead
		if cancelled {
			wait = idleCancelGrace
		}
		c.endIdle(gen, wait)
	}
	stopTimer := c.after(timeout, func() { c.endIdle(gen, c.timing.perRead) })
	defer stopTimer()
	ended, err := c.idleEnded(tag, gen, &budget)
	return idled{selected: ended.selected || changed.selected, notified: ended.notified || changed.notified}, err
}

// markIdleEnded ends the IDLE of generation gen at once, under the lock, so neither the timer nor
// a cancel sends DONE after the server has ended it itself.
func (c *Client) markIdleEnded(gen int) {
	c.idleMu.Lock()
	defer c.idleMu.Unlock()
	if gen == c.idleGen {
		c.idleStage = idleEnded
	}
}

// idleResponse is one response within what the IDLE has left of its time and bytes.
func (c *Client) idleResponse(b *idleBudget) (response, error) {
	left := time.Until(b.deadline)
	if left <= 0 {
		return response{}, netError(lineconn.ErrTimeout)
	}
	r, n, err := c.read(left)
	if err != nil {
		return response{}, err
	}
	b.bytes = saturatingAdd(b.bytes, n)
	if b.bytes > c.timing.commandTotal {
		return response{}, ErrProtocolViolation
	}
	return r, nil
}

// idleStarted waits for the `+` that starts IDLE; what changed before it.
func (c *Client) idleStarted(tag string, gen int, b *idleBudget) (idled, error) {
	var changed idled
	for range maxUntagged {
		r, err := c.idleResponse(b)
		if err != nil {
			return idled{}, err
		}
		switch {
		case r.kind == respContinuation:
			return changed, nil
		case r.kind == respStatus && r.tag == tag:
			c.markIdleEnded(gen)
			return idled{}, failure(&completion{status: r.status, code: r.code, hasCode: r.hasCode, text: clampText(r.text)})
		case r.kind == respStatus && r.tag != "":
			return idled{}, ErrProtocolViolation
		}
		c.note(&changed, r)
	}
	return idled{}, ErrProtocolViolation
}

// idleEnded reads until IDLE ends, sending DONE at the first change; what changed.
func (c *Client) idleEnded(tag string, gen int, b *idleBudget) (idled, error) {
	var changed idled
	for range maxUntagged {
		r, err := c.idleResponse(b)
		if err != nil {
			return idled{}, err
		}
		switch {
		case r.kind == respStatus && r.tag == tag:
			c.markIdleEnded(gen)
			if r.status != statusOK {
				return idled{}, failure(&completion{status: r.status, code: r.code, hasCode: r.hasCode, text: clampText(r.text)})
			}
			return changed, nil
		case r.kind == respStatus && r.tag != "", r.kind == respContinuation:
			return idled{}, ErrProtocolViolation
		}
		c.note(&changed, r)
		if changed.any() {
			c.endIdle(gen, c.timing.perRead)
		}
	}
	return idled{}, ErrProtocolViolation
}

// cancelIdle is a cancel of the IDLE of gen: DONE (if not sent already), answered within two
// seconds. Before the server's `+` (DONE follows it) the `+` gets two seconds; then the
// connection is closed. Nothing for an IDLE that has ended.
func (c *Client) cancelIdle(gen int) {
	c.idleMu.Lock()
	stage := c.idleStage
	current := gen == c.idleGen
	c.idleMu.Unlock()
	if !current {
		return
	}
	switch stage {
	case idleStarting:
		c.after(idleCancelGrace, func() {
			c.idleMu.Lock()
			defer c.idleMu.Unlock()
			if gen == c.idleGen && c.idleStage == idleStarting {
				c.closeNow()
			}
		})
	case idleWaiting:
		c.endIdle(gen, idleCancelGrace)
	case idleEnding:
		// DONE went before the cancel, with a longer wait for its answer.
		c.after(idleCancelGrace, func() { c.giveUpIdle(gen) })
	}
}

// endIdle sends DONE once for the IDLE of gen, and never for an IDLE that has ended. A server
// that has not ended the IDLE wait later has its connection closed.
func (c *Client) endIdle(gen int, wait time.Duration) {
	c.idleMu.Lock()
	defer c.idleMu.Unlock()
	if gen != c.idleGen || c.idleStage != idleWaiting {
		return
	}
	c.idleStage = idleEnding
	// Written under the lock, so the IDLE cannot end, and the next command start, before it.
	_ = c.conn.Write([]byte("DONE\r\n"))
	c.after(wait, func() { c.giveUpIdle(gen) })
}

func (c *Client) giveUpIdle(gen int) {
	c.idleMu.Lock()
	defer c.idleMu.Unlock()
	if gen == c.idleGen && c.idleStage == idleEnding {
		c.closeNow()
	}
}

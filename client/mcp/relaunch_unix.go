// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package mcp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/outwright/outwright-engine/client"
)

func inode(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Ino)
	}
	return 0
}

// newSwitcher moves the session to exe in place: the new executable is first tried beside this
// process with the handshake, off the input, to see it start and take it; then this process
// becomes it (exec: the same process, the same input and output), handed the session through a
// pipe it inherits.
func newSwitcher(exe string) *switcher {
	args := append([]string(nil), os.Args...)
	if len(args) == 0 {
		args = []string{exe}
	}
	return &switcher{interval: 2 * time.Second, settle: time.Second, retry: 5 * time.Second, retryCap: 5 * time.Minute, tries: 6,
		now: time.Now,
		prepare: func(ctx context.Context, hs resume) (any, error) {
			trial, err := startChild(ctx, exe, args[1:], hs, handshakeWait)
			if err != nil {
				return nil, err
			}
			endChild(trial)
			return exe, nil
		},
		commit: func(ctx context.Context, _ any, r resume) (*successor, error) {
			return nil, execWith(ctx, exe, args, r)
		},
		abort:    func(any) {},
		children: client.Children,
		say:      sayToStderr,
	}
}

// handoverBuffer is the buffer asked for the socket the session is handed over on. The largest
// handover is about 218 KB: initialize and initialized at maxHandshake each and the carry at
// maxCarry, 160 KiB together, base64 in JSON. The system may give less: Linux caps the request
// at net.core.wmem_max, 212992 bytes by default, which it doubles to 425984, so the largest
// handover fits there by default; a system set lower may refuse it, a failed try like any other.
const handoverBuffer = 1 << 20

// execWith becomes exe with args, handing it r through a socket: written whole before the exec,
// and read and closed by the new process. A session the socket cannot hold is a failed move,
// tried again later as any other. A stop of ctx wins over the move; an exec that fails leaves
// this process as it was.
func execWith(ctx context.Context, exe string, args []string, r resume) error {
	line, err := r.line()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	syscall.ForkLock.RLock()
	p, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err == nil {
		unix.CloseOnExec(p[0])
		unix.CloseOnExec(p[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return err
	}
	readEnd := p[0]
	defer func() { _ = unix.Close(readEnd) }()
	// Room asked for at both ends: on some systems a stream socket's data is held at the reader.
	_ = unix.SetsockoptInt(p[0], unix.SOL_SOCKET, unix.SO_RCVBUF, handoverBuffer)
	_ = unix.SetsockoptInt(p[1], unix.SOL_SOCKET, unix.SO_SNDBUF, handoverBuffer)
	if err := unix.SetNonblock(p[1], true); err != nil {
		_ = unix.Close(p[1])
		return err
	}
	n, err := unix.Write(p[1], line)
	_ = unix.Close(p[1])
	if err != nil || n != len(line) {
		return errors.New("mcp: the session does not fit the handover")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	env := withHandover(os.Environ(), "fd:"+strconv.Itoa(readEnd))
	// No other process may be started while the read end is inheritable.
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()
	if _, err := unix.FcntlInt(uintptr(readEnd), unix.F_SETFD, 0); err != nil {
		return err
	}
	err = syscall.Exec(exe, args, env)
	unix.CloseOnExec(readEnd)
	if err != nil {
		return err
	}
	return errors.New("mcp: exec returned")
}

// handoverWait is how long a new process waits for the session on its socket, which was
// written whole before the exec.
const handoverWait = 2 * time.Second

// handoverDeadline is when a read of the handover is cut off (for a test, which gives one already
// past).
var handoverDeadline = func() time.Time { return time.Now().Add(handoverWait) }

// readHandover reads the session from the socket fd and closes it. An fd that is not a socket
// is left alone, and a read is cut off after handoverWait and maxHandover, so a variable naming
// another fd never holds the server up; a whole line read by then is kept.
func readHandover(fd int) []byte {
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return nil
	}
	if unix.SetNonblock(fd, true) != nil {
		return nil
	}
	f := os.NewFile(uintptr(fd), "handover")
	if f == nil {
		return nil
	}
	defer f.Close()
	if f.SetReadDeadline(handoverDeadline()) != nil {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(f, maxHandover))
	if err != nil && !bytes.HasSuffix(b, []byte("\n")) {
		return nil
	}
	return b
}

// sourceFor reads the client's input. Standard input is polled, so a wait ends with nothing
// read: no read is left pending when the process becomes the new executable, and no input lost.
// A wait ends as well once ctx does (the process stopped), through a pipe polled beside it.
func sourceFor(ctx context.Context, in io.Reader) source {
	if f, ok := in.(*os.File); ok {
		if fd := f.Fd(); fd <= math.MaxInt32 {
			p := &pollSource{f: f, fd: int32(fd), wake: -1, buf: make([]byte, 64<<10)}
			if r, w, err := os.Pipe(); err == nil {
				if rfd := r.Fd(); rfd <= math.MaxInt32 {
					p.wake, p.wakeFile = int32(rfd), r
				}
				go func() {
					<-ctx.Done()
					_, _ = w.Write([]byte{0})
					_ = w.Close()
				}()
			}
			return p
		}
	}
	return newReaderSource(ctx, in)
}

type pollSource struct {
	f  *os.File
	fd int32
	// wake is the pipe that turns readable once the session is stopped; -1 when there is none.
	wake int32
	// wakeFile holds the pipe's end open for as long as the source is polled.
	wakeFile *os.File
	buf      []byte
}

func (p *pollSource) next(d time.Duration) ([]byte, error) {
	ms := int(min(d.Milliseconds(), math.MaxInt32))
	fds := []unix.PollFd{{Fd: p.fd, Events: unix.POLLIN}}
	if p.wake >= 0 {
		fds = append(fds, unix.PollFd{Fd: p.wake, Events: unix.POLLIN})
	}
	n, err := unix.Poll(fds, ms)
	if errors.Is(err, unix.EINTR) || (err == nil && n == 0) {
		return nil, nil
	}
	if err == nil && len(fds) > 1 && fds[1].Revents != 0 {
		return nil, nil
	}
	// Ready, or polling failed (the read then waits as a plain one).
	k, err := p.f.Read(p.buf)
	return append([]byte(nil), p.buf[:max(k, 0)]...), err
}

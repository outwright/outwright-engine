// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"os"
	"strconv"
	"sync"
)

// The daemon's log is turned over at logLimit octets, keeping logKeep older files beside it
// (daemon.log.1 the newest of them).
const (
	logLimit = 10 << 20
	logKeep  = 3
)

// logFile is a log that is turned over before a write would take it past limit: the file becomes
// path.1, path.1 becomes path.2, and so on to path.keep, the oldest dropped. Every file is the
// owner's alone.
type logFile struct {
	mu          sync.Mutex
	path        string
	limit, keep int
	f           *os.File
	size        int64
	// reopening is set while a turn-over has not yet opened its new file.
	reopening bool
	// openFile opens a file of the log: os.OpenFile, or a test's stand-in.
	openFile func(name string, flag int, perm os.FileMode) (*os.File, error)
}

func openLog(path string, limit, keep int) (*logFile, error) {
	l := &logFile{path: path, limit: limit, keep: keep, openFile: os.OpenFile}
	f, size, err := l.open()
	if err != nil {
		return nil, err
	}
	l.f, l.size = f, size
	return l, nil
}

// open opens the file at path for appending, with its size.
func (l *logFile) open() (*os.File, int64, error) {
	f, err := l.openFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	// A file made by an earlier build with other permissions is the owner's alone from now on.
	_ = f.Chmod(0o600)
	return f, info.Size(), nil
}

// Write writes p, turning the log over first when p would take it past its limit. A turn-over
// that cannot open its new file never loses the line: it goes into the file still open, and the
// next Write tries the new file again.
func (l *logFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return 0, os.ErrClosed
	}
	switch {
	case l.reopening:
		_ = l.reopen()
	case l.size > 0 && l.size+int64(len(p)) > int64(l.limit):
		l.rotate()
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, err
}

// rotate moves the files along and opens a new one at path; the file open is kept until then.
func (l *logFile) rotate() {
	_ = os.Remove(l.path + "." + strconv.Itoa(l.keep))
	for i := l.keep - 1; i >= 1; i-- {
		_ = os.Rename(l.path+"."+strconv.Itoa(i), l.path+"."+strconv.Itoa(i+1))
	}
	if l.keep > 0 {
		_ = os.Rename(l.path, l.path+".1")
	} else {
		_ = os.Remove(l.path)
	}
	_ = l.reopen()
}

// reopen opens the file at path in place of the one open, which is closed only once the new one
// is open; until then reopening says the next Write tries again.
func (l *logFile) reopen() error {
	f, size, err := l.open()
	if err != nil {
		l.reopening = true
		return err
	}
	_ = l.f.Close()
	l.f, l.size, l.reopening = f, size, false
	return nil
}

// Close closes the log.
func (l *logFile) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

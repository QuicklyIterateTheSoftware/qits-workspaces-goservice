//go:build linux

package daemonproxy

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	defaultTUICols = 100
	defaultTUIRows = 30
	maxTUICols     = 1000
	maxTUIRows     = 1000
)

// linuxPTY is a pure-Go Linux pseudo-terminal backed by /dev/ptmx and
// TIOCGPTN/TIOCSPTLCK/TIOCSWINSZ.
type linuxPTY struct {
	master    *os.File
	slavePath string
	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

// openLinuxPTY allocates a new pseudo-terminal pair on Linux, unlocks the
// slave device, sets non-blocking mode for Go netpoller integration, and
// applies the initial window size.
func openLinuxPTY(cols, rows int) (*linuxPTY, error) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open(/dev/ptmx): %w", err)
	}
	ptyNum, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("TIOCGPTN: %w", err)
	}
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("TIOCSPTLCK: %w", err)
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("setnonblock(/dev/ptmx): %w", err)
	}
	p := &linuxPTY{
		master:    os.NewFile(uintptr(fd), "/dev/ptmx"),
		slavePath: fmt.Sprintf("/dev/pts/%d", ptyNum),
	}
	p.Resize(cols, rows)
	return p, nil
}

// openSlave opens the slave device (/dev/pts/<n>) for handing to a child
// process as its stdin/stdout/stderr. The parent must close the returned file
// after cmd.Start so the master sees EIO/EOF when the child exits.
func (p *linuxPTY) openSlave() (*os.File, error) {
	fd, err := unix.Open(p.slavePath, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open(%s): %w", p.slavePath, err)
	}
	return os.NewFile(uintptr(fd), p.slavePath), nil
}

// Read reads output from the master side, mapping EIO and closed-file errors
// to io.EOF so reader loops terminate cleanly when the child exits or closes.
func (p *linuxPTY) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	if p.closed.Load() {
		return 0, io.EOF
	}
	n, err := p.master.Read(b)
	if err != nil {
		if errors.Is(err, syscall.EIO) || errors.Is(err, os.ErrClosed) || p.closed.Load() {
			return n, io.EOF
		}
		return n, err
	}
	return n, nil
}

// Write writes input bytes to the master side, looping on short writes.
func (p *linuxPTY) Write(b []byte) (int, error) {
	if p.closed.Load() {
		return 0, os.ErrClosed
	}
	written := 0
	for written < len(b) {
		n, err := p.master.Write(b[written:])
		written += n
		if err != nil {
			return written, err
		}
		if n <= 0 {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

// Resize sets the terminal window size via TIOCSWINSZ, delivering SIGWINCH to
// the foreground process group. Non-positive dimensions are ignored; large
// values are clamped to prevent uint16 overflow.
func (p *linuxPTY) Resize(cols, rows int) {
	if p.closed.Load() || cols <= 0 || rows <= 0 {
		return
	}
	cols = min(cols, maxTUICols)
	rows = min(rows, maxTUIRows)
	raw, err := p.master.SyscallConn()
	if err != nil {
		return
	}
	ws := &unix.Winsize{
		Row: uint16(rows),
		Col: uint16(cols),
	}
	_ = raw.Control(func(fd uintptr) {
		_ = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, ws)
	})
}

// Close closes the master PTY descriptor. Safe to call multiple times and
// concurrently with Read/Write/Resize.
func (p *linuxPTY) Close() error {
	p.closeOnce.Do(func() {
		p.closed.Store(true)
		p.closeErr = p.master.Close()
	})
	return p.closeErr
}

// killProcessGroup sends sig to the process group identified by pgid.
func killProcessGroup(pgid int, sig syscall.Signal) error {
	if pgid <= 0 {
		return nil
	}
	return syscall.Kill(-pgid, sig)
}

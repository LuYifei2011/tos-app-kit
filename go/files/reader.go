package files

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"sync"
)

// File reads a single NAS file as the user who opened it. ReadAt may run in
// parallel with other reads and does not change the Read/Seek position.
// A File must not be copied or shared between users. Close it after use.
type File struct {
	session *platformSession
	entry   Entry
	ctx     context.Context
	cancel  context.CancelCauseFunc

	mu     sync.Mutex // sequential cursor and its current HTTP response
	offset int64
	body   io.ReadCloser
}

var (
	_ io.ReaderAt       = (*File)(nil)
	_ io.ReadSeekCloser = (*File)(nil)
)

// Open checks the session, directory chain and file metadata. No file bytes
// are fetched until the first read. The request context bounds File's lifetime.
func (h *Handler) Open(r *http.Request, requested string) (*File, error) {
	session, entry, err := h.lookup(r, requested)
	if err != nil {
		return nil, err
	}
	if entry.Kind != "file" {
		return nil, notRegular
	}
	if entry.Size == nil {
		return nil, upstreamInvalid
	}
	ctx, cancel := context.WithCancelCause(r.Context())
	return &File{session: session, entry: *entry, ctx: ctx, cancel: cancel}, nil
}

// Size returns the byte length observed at Open, suitable for zip.NewReader.
func (f *File) Size() int64 { return *f.entry.Size }

// Entry returns a copy of the opening metadata.
func (f *File) Entry() Entry {
	entry := f.entry
	entry.Size = new(f.Size())
	return entry
}

// Verify rechecks access, size and modification time. This can detect changes
// across downloads but cannot guarantee a snapshot of a mutable file.
func (f *File) Verify() error {
	if err := readContextError(f.ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(f.ctx, f.session.handler.timeout)
	defer cancel()
	shares, err := f.session.shares(ctx)
	if err != nil {
		return err
	}
	now, err := f.session.stat(ctx, shares, f.entry.Path)
	if err != nil {
		return err
	}
	if now.Kind != "file" || now.Size == nil || *now.Size != f.Size() || now.ModifiedAt != f.entry.ModifiedAt {
		return ErrFileChanged
	}
	return nil
}

// ReadAt fetches only the requested bytes. A short read across the known
// end returns io.EOF. An incomplete upstream response is never a normal EOF.
func (f *File) ReadAt(p []byte, off int64) (int, error) {
	if err := readContextError(f.ctx); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, fs.ErrInvalid
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= f.Size() {
		return 0, io.EOF
	}
	want := min(int64(len(p)), f.Size()-off)
	ctx, cancel := context.WithTimeout(f.ctx, f.session.handler.timeout)
	defer cancel()
	body, err := f.download(ctx, off, want, true)
	if err != nil {
		return 0, err
	}
	defer body.Close()
	n, err := io.ReadFull(body, p[:want])
	if err != nil {
		return n, readFailure(ctx, err)
	}
	if err := checkEnd(ctx, body); err != nil {
		return 0, err
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// Read streams successive bytes over one response, including after a Seek.
func (f *File) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := readContextError(f.ctx); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	remaining := f.Size() - f.offset
	if remaining <= 0 {
		return 0, io.EOF
	}
	if f.body == nil {
		body, err := f.download(f.ctx, f.offset, remaining, f.offset != 0)
		if err != nil {
			return 0, err
		}
		f.body = body
	}
	n, err := f.body.Read(p[:min(int64(len(p)), remaining)])
	last := int64(n) == remaining
	if last && err == nil {
		err = checkEnd(f.ctx, f.body)
	} else if err != nil && !(last && err == io.EOF) {
		err = readFailure(f.ctx, err)
	}
	if err != nil || last {
		f.closeBody()
	}
	// ReadFull and CopyN discard errors once they have all requested bytes.
	// Withhold the last byte until the response boundary has been verified.
	if last && err != nil && err != io.EOF {
		n--
	}
	f.offset += int64(n)
	return n, err
}

// Seek changes the sequential position without doing any network I/O.
func (f *File) Seek(offset int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := readContextError(f.ctx); err != nil {
		return 0, err
	}
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += f.offset
	case io.SeekEnd:
		offset += f.Size()
	default:
		return 0, fs.ErrInvalid
	}
	// Both bases are nonnegative, so positive overflow also lands below zero.
	if offset < 0 {
		return 0, fs.ErrInvalid
	}
	if offset != f.offset {
		f.closeBody()
		f.offset = offset
	}
	return offset, nil
}

// Close interrupts pending reads and releases the sequential response.
func (f *File) Close() error {
	f.cancel(fs.ErrClosed)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeBody()
	return nil
}

func (f *File) closeBody() {
	if f.body != nil {
		f.body.Close()
		f.body = nil
	}
}

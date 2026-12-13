package files

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrFileChanged indicates a size or modification time mismatch.
	ErrFileChanged error = &serviceError{409, "FILE_CHANGED", "File changed during reading"}
	notRegular           = &serviceError{409, "FILE_NOT_REGULAR", "A regular file is required"}
)

func (f *File) download(ctx context.Context, off, length int64, partial bool) (io.ReadCloser, error) {
	var span string
	if partial {
		span = byteSpan(off, length)
	}
	res, err := f.requestDownload(ctx, span)
	if err != nil {
		return nil, err
	}
	if err := f.validateBody(res, span, length); err != nil {
		res.Body.Close()
		return nil, err
	}
	return res.Body, nil
}

func byteSpan(off, length int64) string {
	return fmt.Sprintf("%d-%d", off, off+length-1)
}

func (f *File) requestDownload(ctx context.Context, span string) (*http.Response, error) {
	// fileDownload expects the whole path encoded once, with spaces as %20.
	query := "paths=" + strings.ReplaceAll(url.QueryEscape(f.entry.Path), "+", "%20")
	req, err := f.session.request(ctx, "fileDownload", query)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	if span != "" {
		req.Header.Set("Range", "bytes="+span)
	}
	if modified, err := time.Parse(time.RFC3339, f.entry.ModifiedAt); err == nil {
		req.Header.Set("If-Unmodified-Since", modified.Format(http.TimeFormat))
	}
	// One round trip retains the platform transport's connection/header
	// timeouts and bypasses redirects and the JSON client's total timeout.
	res, err := f.session.handler.client.Transport.RoundTrip(req)
	if err != nil {
		return nil, readFailure(ctx, err)
	}
	if err := f.validateDownload(res, span != ""); err != nil {
		res.Body.Close()
		return nil, err
	}
	return res, nil
}

func (f *File) validateDownload(res *http.Response, partial bool) error {
	switch res.StatusCode {
	case http.StatusUnauthorized:
		return expired
	case http.StatusForbidden:
		return accessDenied
	case http.StatusNotFound:
		return missingLeaf
	case http.StatusPreconditionFailed, http.StatusRequestedRangeNotSatisfiable:
		// We never ask for an interval outside the opening size.
		return ErrFileChanged
	case http.StatusPartialContent:
		if !partial {
			return upstreamInvalid
		}
	case http.StatusOK:
		if partial || len(res.Header.Values("Content-Range")) != 0 {
			return upstreamInvalid
		}
	default:
		return upstreamUnavailable
	}
	if enc := res.Header.Values("Content-Encoding"); res.Uncompressed || len(enc) > 1 || (len(enc) == 1 && !strings.EqualFold(enc[0], "identity")) {
		return upstreamInvalid
	}
	if last := res.Header.Get("Last-Modified"); last != "" && f.entry.ModifiedAt != "" {
		modified, err := http.ParseTime(last)
		if err != nil {
			return upstreamInvalid
		}
		if modified.UTC().Format(time.RFC3339) != f.entry.ModifiedAt {
			return ErrFileChanged
		}
	}
	return nil
}

func (f *File) contentSpan(header http.Header) (string, error) {
	values := header.Values("Content-Range")
	if len(values) != 1 {
		return "", upstreamInvalid
	}
	value, ok := strings.CutPrefix(values[0], "bytes ")
	span, total, found := strings.Cut(value, "/")
	size, err := strconv.ParseInt(total, 10, 64)
	if !ok || !found || err != nil || size < 0 || strconv.FormatInt(size, 10) != total {
		return "", upstreamInvalid
	}
	if size != f.Size() {
		return "", ErrFileChanged
	}
	return span, nil
}

func (f *File) validateBody(res *http.Response, span string, length int64) error {
	if span != "" {
		got, err := f.contentSpan(res.Header)
		if err != nil {
			return err
		}
		if got != span {
			return upstreamInvalid
		}
	}
	// Some platform failures are JSON or login pages with status 200.
	media, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	disposition, _, _ := mime.ParseMediaType(res.Header.Get("Content-Disposition"))
	if media == "multipart/byteranges" || (disposition != "attachment" &&
		(media == "application/json" || media == "text/json" || strings.HasSuffix(media, "+json") || media == "text/html" || media == "application/xhtml+xml")) {
		return upstreamInvalid
	}
	if res.ContentLength >= 0 && res.ContentLength != length {
		if span == "" {
			return ErrFileChanged
		}
		return upstreamInvalid
	}
	return nil
}

// Content-Length can be absent on a chunked response. Check the actual
// boundary with at most one extra byte, never buffering the remainder.
func checkEnd(ctx context.Context, body io.Reader) error {
	var extra [1]byte
	_, err := io.ReadFull(body, extra[:])
	switch err {
	case io.EOF:
		return nil
	case nil:
		return upstreamInvalid
	default:
		return readFailure(ctx, err)
	}
}

func readContextError(ctx context.Context) error {
	if context.Cause(ctx) == fs.ErrClosed {
		return fs.ErrClosed
	}
	return ctx.Err()
}

func readFailure(ctx context.Context, err error) error {
	if cause := readContextError(ctx); cause != nil {
		return cause
	}
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return io.ErrUnexpectedEOF
	}
	return upstreamUnavailable
}

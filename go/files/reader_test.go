package files

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"net/http"
	"path"
	"strings"
	"testing"
	"time"
)

func TestReadAtAndSeekBoundaries(t *testing.T) {
	f, stats := openTestContent(t, []byte("abcdef"))
	buf := make([]byte, 4)
	if n, err := f.ReadAt(buf, 4); n != 2 || err != io.EOF || string(buf[:n]) != "ef" {
		t.Fatalf("tail: %d %q %v", n, buf, err)
	}
	if n, err := f.ReadAt(buf, 6); n != 0 || err != io.EOF {
		t.Fatalf("at EOF: %d %v", n, err)
	}
	if _, err := f.ReadAt(buf, -1); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("negative offset: %v", err)
	}
	if n, err := f.ReadAt(nil, math.MaxInt64); n != 0 || err != nil {
		t.Fatalf("empty read: %d %v", n, err)
	}
	if _, err := f.Seek(2, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(math.MaxInt64, io.SeekCurrent); !errors.Is(err, fs.ErrInvalid) {
		t.Fatal("seek overflow")
	}
	if pos, err := f.Seek(0, io.SeekCurrent); pos != 2 || err != nil || stats.requests.Load() != 1 {
		t.Fatalf("cursor %d, %v, downloads %d", pos, err, stats.requests.Load())
	}
	empty, stats := openTestContent(t, nil)
	if n, err := empty.Read(buf); n != 0 || err != io.EOF || stats.requests.Load() != 0 {
		t.Fatalf("empty file: %d %v", n, err)
	}
}

// A transport fixture lets tests supply responses no compliant HTTP server
// would send and stall a download until its owning context is cancelled.
func downloadFixture(t *testing.T, r *http.Request, download transportFunc) (*File, map[string]any) {
	t.Helper()
	const name = "/Volume1/docs/file"
	entry := item(name, "file")
	entry["size"] = 6
	entry["m_time_stamp"] = 1700000000
	h := fixture(t, Options{}, func(r *http.Request) any {
		if r.URL.Query().Get("path") == name {
			return ok(entry)
		}
		return normal(r)
	})
	metadata := h.client.Transport
	h.client.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		if path.Base(req.URL.Path) == "fileDownload" {
			return download(req)
		}
		return metadata.RoundTrip(req)
	})
	f, err := h.Open(r, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f, entry
}

func TestRejectInvalidDownload(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		span, body string
		want       error
	}{
		{"ignored range", 200, "", "abcdef", upstreamInvalid},
		{"wrong offset", 206, "bytes 0-2/6", "abc", upstreamInvalid},
		{"changed size", 206, "bytes 1-3/7", "bcd", ErrFileChanged},
		{"short response", 206, "bytes 1-3/6", "bc", io.ErrUnexpectedEOF},
		{"overlong response", 206, "bytes 1-3/6", "bcde", upstreamInvalid},
		{"invalidated range", 416, "bytes */3", "err", ErrFileChanged},
		{"expired", 401, "", "secret", expired},
		{"denied", 403, "", "secret", fs.ErrPermission},
		{"precondition", 412, "", "secret", ErrFileChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := downloadFixture(t, userRequest("/", "alice"), func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("If-Unmodified-Since") != "Tue, 14 Nov 2023 22:13:20 GMT" {
					t.Error("missing file version precondition")
				}
				h := http.Header{}
				if tc.span != "" {
					h.Set("Content-Range", tc.span)
				}
				return &http.Response{StatusCode: tc.status, ContentLength: -1, Header: h, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			n, err := f.ReadAt(make([]byte, 3), 1)
			if !errors.Is(err, tc.want) || n == 3 || strings.Contains(err.Error(), "secret") {
				t.Fatalf("read %d: %v, want %v", n, err, tc.want)
			}
		})
	}
}

func TestCopyRejectsBadStreams(t *testing.T) {
	for _, tc := range []struct {
		body, media, encoding string
		want                  error
	}{
		{"abcdefg", "application/octet-stream", "", upstreamInvalid},
		{"abc", "application/octet-stream", "", io.ErrUnexpectedEOF},
		{"<html>", "text/html", "", upstreamInvalid},
		{"123456", "application/problem+json", "", upstreamInvalid},
		{"abcdef", "application/octet-stream", "gzip", upstreamInvalid},
	} {
		f, _ := downloadFixture(t, userRequest("/", "alice"), func(r *http.Request) (*http.Response, error) {
			h := http.Header{"Content-Type": {tc.media}}
			if tc.encoding != "" {
				h.Set("Content-Encoding", tc.encoding)
			}
			return &http.Response{StatusCode: 200, ContentLength: -1, Header: h, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})
		if n, err := io.CopyN(io.Discard, f, f.Size()); !errors.Is(err, tc.want) || n == f.Size() {
			t.Fatalf("copied %q: %d, %v", tc.body, n, err)
		}
	}
}

func TestVerifyDetectsSameSizeReplacement(t *testing.T) {
	f, entry := downloadFixture(t, userRequest("/", "alice"), nil)
	metadata := f.Entry()
	*metadata.Size = 1
	if f.Size() != 6 {
		t.Fatal("caller mutated opening size")
	}
	entry["m_time_stamp"] = 1700000001
	if err := f.Verify(); !errors.Is(err, ErrFileChanged) {
		t.Fatalf("changed file: %v", err)
	}
}

func TestDownloadLifetime(t *testing.T) {
	for _, closeFile := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		started := make(chan struct{})
		f, _ := downloadFixture(t, userRequest("/", "alice").WithContext(ctx), func(r *http.Request) (*http.Response, error) {
			close(started)
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		done := make(chan error, 1)
		go func() {
			_, err := f.Read(make([]byte, 3))
			done <- err
		}()
		<-started
		want := context.Canceled
		if closeFile {
			want = fs.ErrClosed
			go f.Close()
		} else {
			cancel()
		}
		select {
		case err := <-done:
			if !errors.Is(err, want) {
				t.Errorf("interrupted read: %v, want %v", err, want)
			}
		case <-time.After(2 * time.Second):
			t.Error("pending read did not stop")
		}
		cancel()
	}
}

func TestMultipartMatchesEachRequestedRangeOnce(t *testing.T) {
	const tail = "--test\r\nContent-Range: bytes 4-5/6\r\n\r\nef\r\n"
	const head = "--test\r\nContent-Range: bytes 0-1/6\r\n\r\nab\r\n"
	for _, tc := range []struct {
		name, parts string
		want        error
	}{
		{"reordered", tail + head, nil},
		{"missing", tail, upstreamInvalid},
		{"duplicate", tail + tail, upstreamInvalid},
		{"extra", tail + head + tail, upstreamInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := downloadFixture(t, userRequest("/", "alice"), func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: 206,
					Header:     http.Header{"Content-Type": {"multipart/byteranges; boundary=test"}},
					Body:       io.NopCloser(strings.NewReader(tc.parts + "--test--\r\n")),
				}, nil
			})
			first, last := make([]byte, 2), make([]byte, 2)
			err := f.ReadRanges(Range{0, first}, Range{4, last})
			if !errors.Is(err, tc.want) || tc.want == nil && (string(first) != "ab" || string(last) != "ef") {
				t.Fatalf("ranges: %q %q, %v", first, last, err)
			}
		})
	}
}

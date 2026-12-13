package files

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type downloadStats struct {
	requests atomic.Int64
	bytes    atomic.Int64
}

type countedResponse struct {
	http.ResponseWriter
	size *atomic.Int64
}

func (w countedResponse) Write(p []byte) (int, error) {
	w.size.Add(int64(len(p)))
	return w.ResponseWriter.Write(p)
}

func openTestContent(t *testing.T, data []byte) (*File, *downloadStats) {
	t.Helper()
	const name = "/Volume1/docs/资料 +#%?&.zip"
	stats := new(downloadStats)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/fileManage/fileDownload" {
			stats.requests.Add(1)
			if r.Method != "GET" || r.URL.Query().Get("paths") != name || strings.Contains(r.URL.RawQuery, "+") {
				t.Errorf("unexpected download request: %s %s", r.Method, r.URL)
			}
			for k, v := range map[string]string{"TMSESSNAME": "session", "X-Csrf-Token": "csrf", "userName": "alice"} {
				if c, err := r.Cookie(k); err != nil || c.Value != v {
					t.Errorf("missing or incorrect %s cookie", k)
				}
			}
			if len(r.Cookies()) != 3 || r.Header.Get("Authorization") != "" || r.Header.Get("X-Csrf-Token") != "csrf" || r.Header.Get("Accept-Encoding") != "identity" {
				t.Error("unexpected download headers")
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			http.ServeContent(countedResponse{w, &stats.bytes}, r, name, time.Time{}, bytes.NewReader(data))
			return
		}
		if r.URL.Path == "/v2/fileManage/folderInfoAll" && r.URL.Query().Get("path") == name {
			entry := item(name, "file")
			entry["size"] = len(data)
			json.NewEncoder(w).Encode(ok(entry))
			return
		}
		json.NewEncoder(w).Encode(normal(r))
	}))
	t.Cleanup(server.Close)
	h, err := NewHandler(Options{AppID: "example", PlatformURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	r := httptest.NewRequest("GET", "http://nas/api/inspect", nil)
	r.Header.Set("Cookie", "TMSESSNAME=session; X-Csrf-Token=csrf; userName=alice; unrelated=private")
	r.Header.Set("X-Csrf-Token", "csrf")
	r.Header.Set("Authorization", "Bearer private")
	f, err := h.Open(r, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f, stats
}

func TestZIPDirectoryWithoutFullDownload(t *testing.T) {
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	entry, err := w.CreateHeader(&zip.FileHeader{Name: "large.bin", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write(make([]byte, 512<<10)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	f, stats := openTestContent(t, buf.Bytes())
	z, err := zip.NewReader(f, f.Size())
	if err != nil {
		t.Fatal(err)
	}
	if len(z.File) != 1 || z.File[0].Name != "large.bin" || z.File[0].UncompressedSize64 != 512<<10 {
		t.Fatal("unexpected ZIP directory")
	}
	if n := stats.bytes.Load(); n >= int64(buf.Len()) {
		t.Fatalf("listing a %d-byte archive transferred %d bytes", buf.Len(), n)
	}
}

func TestStreamingAndIndependentReads(t *testing.T) {
	data := make([]byte, 128<<10)
	copy(data, "begin")
	copy(data[65535:], "middle")
	copy(data[100008:], "near")
	copy(data[len(data)-8:], "last-one")
	f, stats := openTestContent(t, data)
	got, err := io.ReadAll(f)
	if err != nil || !bytes.Equal(got, data) || stats.requests.Load() != 1 {
		t.Fatalf("sequential read: %d bytes, %d requests, %v", len(got), stats.requests.Load(), err)
	}
	if pos, err := f.Seek(-8, io.SeekEnd); err != nil || pos != int64(len(data))-8 {
		t.Fatalf("seek to tail: %d, %v", pos, err)
	}
	var wg sync.WaitGroup
	for offset, want := range map[int64]string{1: "egin", 65535: "midd", 100008: "near"} {
		wg.Go(func() {
			var p [4]byte
			if n, err := f.ReadAt(p[:], offset); err != nil || n != len(p) || string(p[:]) != want {
				t.Errorf("ReadAt(%d): %d, %q, %v", offset, n, p, err)
			}
		})
	}
	wg.Wait()
	tail, err := io.ReadAll(f)
	if err != nil || string(tail) != "last-one" {
		t.Fatalf("ReadAt disturbed the cursor: %q, %v", tail, err)
	}
	if err := f.Verify(); err != nil {
		t.Fatal(err)
	}
}

func TestDisjointRangesInOneRequest(t *testing.T) {
	f, stats := openTestContent(t, []byte("head.....tail"))
	head, tail := make([]byte, 4), make([]byte, 4)
	if err := f.ReadRanges(Range{0, head}, Range{9, tail}); err != nil {
		t.Fatal(err)
	}
	if string(head) != "head" || string(tail) != "tail" || stats.requests.Load() != 1 {
		t.Fatalf("got %q, %q in %d requests", head, tail, stats.requests.Load())
	}
}

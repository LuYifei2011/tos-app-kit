package appkit_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"sync/atomic"
	"testing"
	"time"

	files "github.com/LuYifei2011/tos-app-kit/go/files"
)

type countWriter struct {
	http.ResponseWriter
	count *atomic.Int64
}

func (w countWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.count.Add(int64(n))
	return n, err
}

func TestPublishedConsumer(t *testing.T) {
	const root = "/home/demo"
	const logSize int64 = 1 << 30
	const tailSize = 4096
	log, err := os.CreateTemp(t.TempDir(), "synthetic-*.log")
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	tail := bytes.Repeat([]byte("12:00:00 ready!\n"), 256)
	if len(tail) != tailSize {
		t.Fatal(len(tail))
	}
	if _, err := log.WriteAt(tail, logSize-tailSize); err != nil {
		t.Fatal(err)
	}

	var data bytes.Buffer
	zw := zip.NewWriter(&data)
	file, err := zw.CreateHeader(&zip.FileHeader{Name: "demo.bin", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, 1<<20)
	for range 64 {
		if _, err := file.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	mod := time.Unix(1700000000, 0).UTC()
	var downloads, sent atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Csrf-Token") != "demo" {
			w.WriteHeader(403)
			return
		}
		entry := func(p string) map[string]any {
			v := map[string]any{"name": path.Base(p), "path": p, "f_type": "file", "m_time_stamp": mod.Unix()}
			switch p {
			case root:
				v["f_type"] = "folder"
			case root + "/test.log":
				v["size"] = logSize
			case root + "/demo.zip":
				v["size"] = data.Len()
			default:
				t.Errorf("unknown entry %q", p)
			}
			return v
		}
		var out any
		switch path.Base(r.URL.Path) {
		case "homeList":
			out = []any{entry(root)}
		case "folderInfoAll":
			out = entry(r.URL.Query().Get("path"))
		case "fileDownload":
			if r.Header.Get("If-Unmodified-Since") != mod.Format(http.TimeFormat) {
				w.WriteHeader(412)
				return
			}
			name := r.URL.Query().Get("paths")
			var src io.ReadSeeker = bytes.NewReader(data.Bytes())
			if name == root+"/test.log" {
				if r.Header.Get("Range") == "" {
					t.Error("unexpected full log request")
					w.WriteHeader(400)
					return
				}
				src = io.NewSectionReader(log, 0, logSize)
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			downloads.Add(1)
			http.ServeContent(countWriter{w, &sent}, r, name, mod, src)
			return
		default:
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"is_login": true, "code": true, "data": out})
	}))
	defer s.Close()
	h, err := files.NewHandler(files.Options{AppID: "demo", PlatformURL: s.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	r := httptest.NewRequest("GET", "http://nas/inspect", nil)
	r.Header.Set("Cookie", "TMSESSNAME=demo; X-Csrf-Token=demo; userName=demo")
	r.Header.Set("X-Csrf-Token", "demo")
	show := func(name string, f *files.File) {
		t.Helper()
		if err := f.Verify(); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s size=%d transfer=%d downloads=%d", name, f.Size(), sent.Swap(0), downloads.Swap(0))
	}
	f, err := h.Open(r, root+"/test.log")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b := make([]byte, tailSize)
	if _, err := f.ReadAt(b, f.Size()-tailSize); err != nil || !bytes.Equal(b, tail) || sent.Load() != tailSize {
		t.Fatal("log tail", err)
	}
	show("read log tail", f)
	z, err := h.Open(r, root+"/demo.zip")
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	zr, err := zip.NewReader(z, z.Size())
	if err != nil || len(zr.File) != 1 || zr.File[0].Name != "demo.bin" || sent.Load() >= z.Size() {
		t.Fatal("zip directory", err)
	}
	show("list archive", z)
	hash := sha256.New()
	n, err := io.Copy(hash, z)
	want := sha256.Sum256(data.Bytes())
	if err != nil || n != z.Size() || !bytes.Equal(want[:], hash.Sum(nil)) || sent.Load() != z.Size() {
		t.Fatal("digest", n, err)
	}
	show("verify snapshot SHA-256", z)
}

package files

import (
	"context"
	"io"
	"io/fs"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
)

// Range requests len(Data) bytes starting at Offset, in caller-owned storage.
type Range struct {
	Offset int64
	Data   []byte
}

// ReadRanges fills disjoint, nonempty ranges in ascending offset order using
// a single request. It does not move the cursor. On error discard all buffers.
func (f *File) ReadRanges(ranges ...Range) error {
	if err := readContextError(f.ctx); err != nil {
		return err
	}
	var end int64
	var spans []string
	pending := make(map[string][]byte, len(ranges))
	for _, r := range ranges {
		if r.Offset < end || len(r.Data) == 0 {
			return fs.ErrInvalid
		}
		length := int64(len(r.Data))
		if length > f.Size()-r.Offset {
			return io.EOF
		}
		end = r.Offset + length
		span := byteSpan(r.Offset, length)
		spans = append(spans, span)
		pending[span] = r.Data
	}
	switch len(ranges) {
	case 0:
		return nil
	case 1:
		_, err := f.ReadAt(ranges[0].Data, ranges[0].Offset)
		return err
	}
	ctx, cancel := context.WithTimeout(f.ctx, f.session.handler.timeout)
	defer cancel()
	res, err := f.requestDownload(ctx, strings.Join(spans, ","))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	media, params, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "multipart/byteranges" || params["boundary"] == "" || len(res.Header.Values("Content-Range")) != 0 {
		return upstreamInvalid
	}
	reader := multipart.NewReader(res.Body, params["boundary"])
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF && len(pending) == 0 {
			return nil
		}
		if err != nil {
			if cause := readContextError(ctx); cause != nil {
				return cause
			}
			return upstreamInvalid
		}
		span, err := f.contentSpan(http.Header(part.Header))
		if err != nil {
			return err
		}
		buf, ok := pending[span]
		if !ok || part.Header.Get("Content-Transfer-Encoding") != "" || part.Header.Get("Content-Encoding") != "" {
			return upstreamInvalid
		}
		if _, err := io.ReadFull(part, buf); err != nil {
			return readFailure(ctx, err)
		}
		if err := checkEnd(ctx, part); err != nil {
			return err
		}
		delete(pending, span)
	}
}

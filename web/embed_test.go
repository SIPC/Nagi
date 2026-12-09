package web

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http/httptest"
	"testing"
	"testing/fstest"
)

// Assets go out gzipped to browsers that accept it and decode to the exact
// file; everything else (no gzip, q=0, a byte range, fonts, index.html) is
// sent as before.
func TestAssetsAreGzippedOnlyWhenAccepted(t *testing.T) {
	js := bytes.Repeat([]byte("export const a = 1;\n"), 500)
	font := bytes.Repeat([]byte{1, 2, 3}, 1000)
	h := handler(fstest.MapFS{
		"index.html":        {Data: []byte("<!doctype html>")},
		"assets/index.js":   {Data: js},
		"assets/font.woff2": {Data: font},
	})
	get := func(path, accept, rng string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		if accept != "" {
			r.Header.Set("Accept-Encoding", accept)
		}
		if rng != "" {
			r.Header.Set("Range", rng)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for range 2 { // the second request is served from the cache
		w := get("/assets/index.js", "br, gzip;q=0.8", "")
		if w.Header().Get("Content-Encoding") != "gzip" || w.Header().Get("Content-Type") != "text/javascript; charset=utf-8" || w.Header().Get("Vary") != "Accept-Encoding" {
			t.Fatalf("headers: %v", w.Header())
		}
		if w.Body.Len() >= len(js)/4 {
			t.Fatalf("not compressed: %d bytes", w.Body.Len())
		}
		z, err := gzip.NewReader(w.Body)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(z); err != nil || !bytes.Equal(got, js) {
			t.Fatalf("decoded body differs: %v", err)
		}
	}
	for _, c := range []struct{ path, accept, rng string }{
		{"/assets/index.js", "", ""},
		{"/assets/index.js", "gzip;q=0, deflate", ""},
		{"/assets/index.js", "gzip", "bytes=0-9"},
		{"/assets/font.woff2", "gzip", ""},
		{"/", "gzip", ""},
	} {
		w := get(c.path, c.accept, c.rng)
		if w.Header().Get("Content-Encoding") != "" {
			t.Fatalf("%+v: compressed", c)
		}
		want := map[string][]byte{"/assets/index.js": js, "/assets/font.woff2": font, "/": []byte("<!doctype html>")}[c.path]
		if c.rng != "" {
			want = js[:10]
		}
		if w.Code/100 != 2 || !bytes.Equal(w.Body.Bytes(), want) {
			t.Fatalf("%+v: %d, %d bytes", c, w.Code, w.Body.Len())
		}
	}
	if w := get("/assets/index.js", "gzip", ""); w.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("cache: %v", w.Header())
	}
}

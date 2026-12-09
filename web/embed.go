// Package web 把前端构建产物打包进二进制。
package web

import (
	"bytes"
	"compress/gzip"
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
)

//go:embed all:dist
var dist embed.FS

const placeholder = `<!doctype html><meta charset="utf-8"><title>Nagi</title>
<p style="font-family:sans-serif;margin:3rem">前端尚未构建。请先在 web 目录执行 <code>pnpm install &amp;&amp; pnpm build</code>，再重新编译 nagi。</p>`

// compressed 返回 p 压缩后的内容，在 gzipped（路径 → func() []byte）里只压一次。没压缩时主脚本有 2.3 MB，
// 首次打开面板要等它下完；压缩后约三分之一。字体（woff2）本身已压缩，不再压。
// 浏览器不收 gzip、请求了一段（Range）或不值得压时返回 nil，照原样发。
func compressed(root fs.FS, gzipped *sync.Map, p string, r *http.Request) []byte {
	switch path.Ext(p) {
	case ".js", ".css", ".svg", ".json", ".map", ".txt":
	default:
		return nil
	}
	if r.Header.Get("Range") != "" || !acceptsGzip(r.Header.Get("Accept-Encoding")) {
		return nil
	}
	f, _ := gzipped.LoadOrStore(p, sync.OnceValue(func() []byte {
		b, err := fs.ReadFile(root, p)
		if err != nil || len(b) < 1024 {
			return nil
		}
		var out bytes.Buffer
		z, _ := gzip.NewWriterLevel(&out, gzip.BestCompression)
		z.Write(b)
		z.Close()
		return out.Bytes()
	}))
	return f.(func() []byte)()
}

// acceptsGzip 看 Accept-Encoding 里有没有 gzip（q=0 表示不收）。
func acceptsGzip(h string) bool {
	for _, part := range strings.Split(h, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.EqualFold(strings.TrimSpace(name), "gzip") {
			q := strings.ReplaceAll(strings.TrimSpace(params), " ", "")
			return q != "q=0" && q != "q=0.0" && q != "q=0.00" && q != "q=0.000"
		}
	}
	return false
}

// Handler 返回静态文件服务。找不到的路径（前端路由）返回 index.html。
func Handler() http.Handler {
	root, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err)
	}
	return handler(root)
}

func handler(root fs.FS) http.Handler {
	gzipped := &sync.Map{}
	index, err := fs.ReadFile(root, "index.html")
	if err != nil {
		index = []byte(placeholder)
	}
	files := http.FileServerFS(root)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if p != "" && p != "index.html" {
			if f, err := root.Open(p); err == nil {
				st, _ := f.Stat()
				f.Close()
				if st != nil && !st.IsDir() {
					if strings.HasPrefix(p, "assets/") {
						// Vite 产物的文件名带内容哈希，可以长期缓存。
						w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
						if gz := compressed(root, gzipped, p, r); gz != nil {
							w.Header().Set("Content-Type", mime.TypeByExtension(path.Ext(p)))
							w.Header().Set("Content-Encoding", "gzip")
							w.Header().Set("Vary", "Accept-Encoding")
							w.Header().Set("Content-Length", strconv.Itoa(len(gz)))
							w.Write(gz)
							return
						}
						w.Header().Set("Vary", "Accept-Encoding")
					}
					files.ServeHTTP(w, r)
					return
				}
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(index)
	})
}

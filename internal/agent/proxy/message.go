package proxy

import (
	"io"
	"net/http"

	"github.com/SIPC/nagi/internal/pkg/i18n"
	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
)

func init() {
	caddy.RegisterModule(message{})
}

// message 是给访客看的提示（服务未运行、没有这个域名），按浏览器的语言显示。Text 是中文，译文登记在 i18n/en.go。
type message struct {
	Status int    `json:"status"`
	Text   string `json:"text"`
}

func (message) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: "http.handlers.nagi_message", New: func() caddy.Module { return new(message) }}
}

func (m message) ServeHTTP(w http.ResponseWriter, r *http.Request, _ caddyhttp.Handler) error {
	accept := r.Header.Get("Accept-Language")
	if accept != "" {
		accept += ", en;q=0.001" // 和网页一样，中文以外的语言显示英文；没有写明语言时是中文
	}
	lang := i18n.Parse(accept)
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Content-Language", string(lang))
	h.Add("Vary", "Accept-Language")
	w.WriteHeader(m.Status)
	_, err := io.WriteString(w, i18n.Text(lang, m.Text))
	return err
}

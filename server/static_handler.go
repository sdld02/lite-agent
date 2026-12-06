package server

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync"
)

// staticHandler 包装嵌入式静态文件服务。
//
// 背景：embed.FS 的 ModTime 为零值，标准 FileServer 因此不产出
// Last-Modified / ETag，浏览器每轮都全量重传 app.css / app.js。
// 这里补两件事：
//  1. 基于「路径 + 内容摘要」的弱 ETag，命中 If-None-Match 时回 304；
//  2. 对可压缩类型做 gzip（CSS/JS 体积约为原始的三分之一）。
//
// ETag 必须包含内容摘要：早期实现只用了文件大小，改文案但字节数不变时
// 浏览器/代理会一直拿到 304，于是“改了前端但页面没变”。摘要只算一次并缓存。
//
// Cache-Control 统一为 no-cache：允许缓存但每次都要校验，
// 配合 ETag 后实际传输量通常是 0 字节，改版也不会拿到过期资源。
type staticHandler struct {
	fs        fs.FS
	fileSrv   http.Handler
	mu        sync.Mutex
	etagCache map[string]string
}

func newStaticHandler(staticFS fs.FS) http.Handler {
	return &staticHandler{
		fs:        staticFS,
		fileSrv:   http.FileServer(http.FS(staticFS)),
		etagCache: make(map[string]string),
	}
}

// etagFor 返回该路径的弱 ETag；文件不存在或为目录时返回空串。
func (h *staticHandler) etagFor(name string) string {
	h.mu.Lock()
	cached, ok := h.etagCache[name]
	h.mu.Unlock()
	if ok {
		return cached
	}

	f, err := h.fs.Open(name)
	if err != nil {
		return ""
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return ""
	}

	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return ""
	}
	etag := `W/"` + hex.EncodeToString(sum.Sum(nil)[:8]) + `"`

	h.mu.Lock()
	h.etagCache[name] = etag
	h.mu.Unlock()
	return etag
}

func (h *staticHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if name == "" || name == "." {
		name = "index.html"
	}

	etag := h.etagFor(name)
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("Cache-Control", "no-cache")
	setStaticSecurityHeaders(w)

	if etag != "" {
		if inm := r.Header.Get("If-None-Match"); inm != "" && strings.Contains(inm, etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}

	if r.Method == http.MethodGet && acceptsGzip(r) && compressible(name) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		gw := gzip.NewWriter(w)
		h.fileSrv.ServeHTTP(&gzipResponseWriter{ResponseWriter: w, gw: gw}, r)
		_ = gw.Close()
		return
	}

	h.fileSrv.ServeHTTP(w, r)
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gw *gzip.Writer
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) {
	return g.gw.Write(b)
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	// 压缩后长度不可预知，必须去掉上游算出的 Content-Length
	g.Header().Del("Content-Length")
	g.ResponseWriter.WriteHeader(code)
}

// setStaticSecurityHeaders 为控制面板的静态资源补安全响应头。
//
// 控制面板可以驱动 shell 等工具执行命令，一旦被第三方页面用 iframe 套壳
// （点击劫持）诱导点击，后果等同于本机命令执行，所以这里必须禁止被嵌套。
//
// CSP 说明：
//   - script-src 'self'：页面只有 app.js 与 vendor 下的本地脚本，没有内联脚本；
//   - style-src 'self'：样式在 app.css 里，已无内联 style 属性；
//   - connect-src 需要放开 ws:/wss:，WebSocket 地址由用户在设置里自由配置。
func setStaticSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy",
		"default-src 'self'; "+
			"script-src 'self'; "+
			"style-src 'self'; "+
			"img-src 'self' data: https: http:; "+
			"connect-src 'self' ws: wss:; "+
			"frame-ancestors 'none'; "+
			"base-uri 'none'; "+
			"object-src 'none'; "+
			"form-action 'self'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		if strings.EqualFold(strings.TrimSpace(strings.SplitN(part, ";", 2)[0]), "gzip") {
			return true
		}
	}
	return false
}

func compressible(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".css", ".js", ".html", ".json", ".svg", ".map", ".txt":
		return true
	}
	return false
}

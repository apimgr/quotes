package metrics

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

type countingReadCloser struct {
	io.ReadCloser
	count int64
}

func (r *countingReadCloser) Read(data []byte) (int, error) {
	n, err := r.ReadCloser.Read(data)
	r.count += int64(n)
	return n, err
}

type responseRecorder struct {
	http.ResponseWriter
	status      int
	size        int64
	wroteHeader bool
}

func (w *responseRecorder) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.status = status
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *responseRecorder) Write(data []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(data)
	w.size += int64(n)
	return n, err
}

func (w *responseRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responseRecorder) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *responseRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return hijacker.Hijack()
}

func (w *responseRecorder) Push(target string, options *http.PushOptions) error {
	pusher, ok := w.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return pusher.Push(target, options)
}

func (w *responseRecorder) ReadFrom(reader io.Reader) (int64, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := io.Copy(struct{ io.Writer }{w.ResponseWriter}, reader)
	w.size += n
	return n, err
}

var (
	pathUUID = regexp.MustCompile(`(?i)/[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}(/|$)`)
	pathHex  = regexp.MustCompile(`(?i)/[0-9a-f]{16,}(/|$)`)
	pathNum  = regexp.MustCompile(`/[0-9]+(/|$)`)
	pathKey  = regexp.MustCompile(`(?i)/(sec_[0-9a-f]{16}|own_[a-z0-9_-]{8,}|[a-z0-9_-]{40,})(/|$)`)
)

func normalizePath(path string) string {
	path = pathKey.ReplaceAllString(path, "/:id$2")
	path = pathUUID.ReplaceAllString(path, "/:id$1")
	path = pathHex.ReplaceAllString(path, "/:id$1")
	path = pathNum.ReplaceAllString(path, "/:id$1")
	if path == "" {
		return "/"
	}
	return path
}

func safeStatus(status int) string {
	if status < 100 || status > 599 {
		return strconv.Itoa(http.StatusInternalServerError)
	}
	return strconv.Itoa(status)
}

func normalizePattern(pattern string) string {
	parts := strings.Fields(pattern)
	if len(parts) == 0 {
		return ""
	}
	pattern = parts[len(parts)-1]
	pattern = strings.TrimSuffix(pattern, "{$}")
	if pattern == "" {
		return "/"
	}
	return pattern
}

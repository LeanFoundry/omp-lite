package server

import "net/http"

// securityHeaders are the browser security headers every response carries.
var securityHeaders = [][2]string{
	{"X-Frame-Options", "SAMEORIGIN"},
	{"X-Content-Type-Options", "nosniff"},
	{"Strict-Transport-Security", "max-age=31536000; includeSubDomains"},
	{"Content-Security-Policy", "default-src 'self'; " +
		"script-src 'self' 'unsafe-inline' 'unsafe-eval' https://www.google.com https://www.gstatic.com; " +
		"style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; " +
		"img-src 'self' data: blob:; " +
		"font-src 'self' data: https://fonts.gstatic.com; " +
		"connect-src 'self' https:; " +
		"frame-src https://www.google.com; " +
		"frame-ancestors 'self';"},
	{"Referrer-Policy", "strict-origin-when-cross-origin"},
	{"Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()"},
	{"Cross-Origin-Embedder-Policy", "credentialless"},
	{"Cross-Origin-Resource-Policy", "same-origin"},
	{"Cross-Origin-Opener-Policy", "same-origin"},
}

// withSecurityHeaders adds securityHeaders to every response of next. They
// are set when the status line is written, replacing any copy, so each
// header is sent once.
func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&securityWriter{ResponseWriter: w}, r)
	})
}

// securityWriter sets the security headers just before the first
// WriteHeader or Write reaches the client.
type securityWriter struct {
	http.ResponseWriter
	wrote bool
}

func (s *securityWriter) setHeaders() {
	if s.wrote {
		return
	}
	s.wrote = true
	h := s.ResponseWriter.Header()
	for _, kv := range securityHeaders {
		h.Set(kv[0], kv[1])
	}
}

func (s *securityWriter) WriteHeader(status int) {
	// 1xx responses are informational; the final status still follows.
	if status >= 200 {
		s.setHeaders()
	}
	s.ResponseWriter.WriteHeader(status)
}

func (s *securityWriter) Write(p []byte) (int, error) {
	s.setHeaders()
	return s.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the real writer for Flush and
// write deadlines.
func (s *securityWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

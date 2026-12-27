package handlers

import "net/http"

// SetUploadedContentHeaders must be called before any write, so that error
// responses carry the headers too.
func SetUploadedContentHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

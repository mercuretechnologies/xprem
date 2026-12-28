package middleware

import (
	"net/http"

	"github.com/gorilla/mux"
)

// NewBodyLimitMiddleware bounds the size of request bodies: reading further
// fails. A handler can set a lower limit of its own, never a higher one.
func NewBodyLimitMiddleware(limit int64) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			next.ServeHTTP(w, r)
		})
	}
}

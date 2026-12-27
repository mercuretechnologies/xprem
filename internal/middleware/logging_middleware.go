package middleware

import (
	"log"
	"net/http"
	"runtime/debug"
	"strings"
	"time"
	"xprem/config"
)

var clientIPHeaders = map[string]bool{
	"ali-cdn-real-ip":           true,
	"cf-connecting-ip":          true,
	"cf-connecting-ipv6":        true,
	"cf-pseudo-ipv4":            true,
	"client-ip":                 true,
	"cloudfront-viewer-address": true,
	"do-connecting-ip":          true,
	"fastly-client-ip":          true,
	"fly-client-ip":             true,
	"forwarded":                 true,
	"forwarded-for":             true,
	"incap-client-ip":           true,
	"true-client-ip":            true,
	"x-appengine-user-ip":       true,
	"x-azure-clientip":          true,
	"x-azure-socketip":          true,
	"x-client-ip":               true,
	"x-cluster-client-ip":       true,
	"x-envoy-external-address":  true,
	"x-forwarded":               true,
	"x-forwarded-for":           true,
	"x-nf-client-connection-ip": true,
	"x-original-forwarded-for":  true,
	"x-real-ip":                 true,
	"x-sucuri-clientip":         true,
	"x-vercel-forwarded-for":    true,
}

func redactHeaders(headers http.Header) http.Header {
	hideClientIP := config.HideIPAddressInLogs()
	redactedHeaders := make(http.Header)
	for key, values := range headers {
		if strings.EqualFold(key, "Authorization") || strings.EqualFold(key, "X-Expo-Access-Token") || strings.EqualFold(key, "local-upload-token") {
			redactedHeaders[key] = []string{"REDACTED"}
		} else if hideClientIP && clientIPHeaders[strings.ToLower(key)] {
			redactedHeaders[key] = []string{"REDACTED"}
		} else {
			redactedHeaders[key] = values
		}
	}
	return redactedHeaders
}

func LoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hc" || r.URL.Path == "/metrics" || r.URL.Path == "/health" {
			next.ServeHTTP(w, r)
			return
		}

		safeHeaders := redactHeaders(r.Header)
		defer func() {
			if err := recover(); err != nil {
				log.Printf("Panic recovered during %s %s\nQuery: %s\nHeaders: %v\nError: %v\nStack Trace:\n%s",
					r.Method, r.RequestURI, r.URL.RawQuery, safeHeaders, err, debug.Stack())
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			}
		}()

		// Telemetry ingestion fires on every app-background of every device;
		// logging each batch would drown the request log.
		if strings.HasSuffix(r.URL.Path, "/v1/logs") || strings.HasSuffix(r.URL.Path, "/v1/metrics") {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()

		log.Printf("Started %s %s with query: %s and headers: %v", r.Method, r.RequestURI, r.URL.RawQuery, safeHeaders)

		recorder := &statusRecorder{ResponseWriter: w, statusCode: http.StatusOK}

		next.ServeHTTP(recorder, r)

		if recorder.statusCode >= 500 {
			log.Printf("Error detected: %s %s returned status %d", r.Method, r.RequestURI, recorder.statusCode)
		}
		log.Printf("Completed %s %d in %v", r.RequestURI, recorder.statusCode, time.Since(start))
	})
}

type statusRecorder struct {
	http.ResponseWriter
	statusCode int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.statusCode = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

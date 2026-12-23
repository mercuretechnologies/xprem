// Copyright (c) 2026 Axel Marciano (Mercure Technologies). All rights reserved.
// This file is governed by the Mercure Technologies Enterprise Edition License
// (see ee/LICENSE); it is NOT covered by the MIT license of this repository.

package observe

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"xprem/config"
	"xprem/internal/cache"
	"xprem/internal/repository"
	"xprem/internal/services"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/require"
)

func resetObserveCache(t *testing.T) {
	t.Helper()
	require.NoError(t, cache.GetCache().Clear())
}

// countingAppRepo counts GetAppByID calls so the cache's effect is observable.
type countingAppRepo struct {
	services.SigningKeyWriter
	calls   int64
	unknown bool
}

func (r *countingAppRepo) GetAppByID(_ context.Context, _ string) (config.AppConfig, error) {
	atomic.AddInt64(&r.calls, 1)
	if r.unknown {
		return config.AppConfig{}, fmt.Errorf("app not found")
	}
	return config.AppConfig{}, nil
}
func (r *countingAppRepo) InsertApp(context.Context, repository.InsertAppParameters) (string, error) {
	return "", nil
}
func (r *countingAppRepo) DeleteAppByID(context.Context, string) error             { return nil }
func (r *countingAppRepo) GetApps(context.Context) ([]config.AppDescriptor, error) { return nil, nil }
func (r *countingAppRepo) UpdateAppNameByID(context.Context, string, string) error { return nil }
func (r *countingAppRepo) UpdateAppGitURLByID(context.Context, string, string) error {
	return nil
}

var _ services.AppRepository = (*countingAppRepo)(nil)

func chain(handler *IngestHandler, repo services.AppRepository) http.Handler {
	router := mux.NewRouter()
	sub := router.PathPrefix("/observe/{APP_ID}").Subrouter()
	sub.Use(CachedAppResolverMiddleware(repo))
	sub.HandleFunc("/{PROJECT_ID}/v1/logs", handler.HandleLogs).Methods(http.MethodPost)
	return router
}

func post(h http.Handler, path, remote string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(`{}`)))
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestCachedAppResolverMemoizesLookup(t *testing.T) {
	resetObserveCache(t)
	repo := &countingAppRepo{}
	h := chain(NewIngestHandler(nil, nil, nil, nil), repo)

	for i := 0; i < 5; i++ {
		rec := post(h, "/observe/known-app/proj/v1/logs", "203.0.113.20:1")
		require.Equal(t, http.StatusNoContent, rec.Code)
	}
	require.Equal(t, int64(1), atomic.LoadInt64(&repo.calls))
}

func TestCachedAppResolverCachesUnknown(t *testing.T) {
	resetObserveCache(t)
	repo := &countingAppRepo{unknown: true}
	h := chain(NewIngestHandler(nil, nil, nil, nil), repo)

	for i := 0; i < 5; i++ {
		rec := post(h, "/observe/ghost-app/proj/v1/logs", "203.0.113.21:1")
		require.Equal(t, http.StatusNotFound, rec.Code)
	}
	require.Equal(t, int64(1), atomic.LoadInt64(&repo.calls))
}

func TestCachedAppResolverRejectsMalformedID(t *testing.T) {
	resetObserveCache(t)
	repo := &countingAppRepo{}
	h := chain(NewIngestHandler(nil, nil, nil, nil), repo)
	rec := post(h, "/observe/%00bad/proj/v1/logs", "203.0.113.22:1")
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Equal(t, int64(0), atomic.LoadInt64(&repo.calls))
}

func limitedChain(perIP, perApp int) http.Handler {
	router := mux.NewRouter()
	sub := router.PathPrefix("/observe/{APP_ID}").Subrouter()
	sub.Use(CachedAppResolverMiddleware(&countingAppRepo{}))
	sub.Use(IngestLimitMiddleware(perIP, perApp))
	sub.HandleFunc("/{PROJECT_ID}/v1/logs", NewIngestHandler(nil, nil, nil, nil).HandleLogs).Methods(http.MethodPost)
	return router
}

func TestIngestLimitThrottlesAnAddressThenTheApp(t *testing.T) {
	resetObserveCache(t)
	h := limitedChain(2, 3)
	path := "/observe/limited-app/proj/v1/logs"

	require.Equal(t, http.StatusNoContent, post(h, path, "203.0.113.30:1").Code)
	require.Equal(t, http.StatusNoContent, post(h, path, "203.0.113.30:1").Code)
	rec := post(h, path, "203.0.113.30:1")
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Equal(t, "60", rec.Header().Get("Retry-After"))

	// The refused request did not count against the app: a third batch still fits.
	require.Equal(t, http.StatusNoContent, post(h, path, "203.0.113.31:1").Code)
	require.Equal(t, http.StatusTooManyRequests, post(h, path, "203.0.113.32:1").Code)

	require.Equal(t, http.StatusNoContent, post(h, "/observe/other-app/proj/v1/logs", "203.0.113.30:1").Code)
}

func TestIngestLimitOfZeroDisablesIt(t *testing.T) {
	resetObserveCache(t)
	h := limitedChain(0, 0)
	for i := 0; i < 10; i++ {
		require.Equal(t, http.StatusNoContent, post(h, "/observe/open-app/proj/v1/logs", "203.0.113.40:1").Code)
	}
}

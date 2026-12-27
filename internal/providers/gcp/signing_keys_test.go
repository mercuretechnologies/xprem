package gcp_test

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"xprem/config"
	"xprem/internal/providers/gcp"
	"xprem/internal/services/signingkeytest"
)

func TestSigningKeysInSecretManager(t *testing.T) {
	var mu sync.Mutex
	values := map[string]string{}
	gcp.UseFakeSecretManager(t, func(w http.ResponseWriter, r *http.Request) {
		versionName := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/"), ":access")
		mu.Lock()
		value, known := values[versionName]
		mu.Unlock()
		if !known {
			gcp.WriteSecretManagerError(w, http.StatusNotFound)
			return
		}
		gcp.WriteSecretPayload(w, value)
	})
	name := func(secret string) string { return "projects/p/secrets/" + secret + "/versions/1" }
	signingkeytest.Run(t, config.KeysModeGCPSM, name, func(name, value string) {
		mu.Lock()
		defer mu.Unlock()
		values[name] = value
	})
}

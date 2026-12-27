package gcp

import (
	"net/http"
	"testing"
)

// UseFakeSecretManager lets a test of another package read secrets from a
// fake Secret Manager.
func UseFakeSecretManager(t *testing.T, handler http.HandlerFunc) {
	useFakeSecretManager(t, handler)
}

// WriteSecretPayload answers a secret read the way Secret Manager does.
func WriteSecretPayload(w http.ResponseWriter, value string) {
	writeSecretPayload(w, value)
}

// WriteSecretManagerError answers a secret read with an error status.
func WriteSecretManagerError(w http.ResponseWriter, status int) {
	writeSecretManagerError(w, status)
}

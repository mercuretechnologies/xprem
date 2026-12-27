package gcp

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	secretmanager "google.golang.org/api/secretmanager/v1"
)

const (
	secretCacheTTL      = 5 * time.Minute
	secretAccessTimeout = 10 * time.Second
)

type cachedSecret struct {
	value     string
	fetchedAt time.Time
}

var (
	secretManagerService *secretmanager.Service
	secretManagerErr     error
	initSecretManager    sync.Once

	secretCache  sync.Map
	secretFlight singleflight.Group
)

func getSecretManager() (*secretmanager.Service, error) {
	initSecretManager.Do(func() {
		opts, err := clientOptions()
		if err != nil {
			secretManagerErr = err
			return
		}
		secretManagerService, secretManagerErr = secretmanager.NewService(context.Background(), opts...)
		if secretManagerErr != nil {
			secretManagerErr = fmt.Errorf("error initializing Secret Manager client: %w", secretManagerErr)
		}
	})
	return secretManagerService, secretManagerErr
}

// FetchSecret reads one Secret Manager secret version, memoized for
// secretCacheTTL: signing paths call it per request.
//
// Unlike aws.FetchSecret it does not exit the process on failure, since one
// app's unreadable secret would otherwise stop the server for every app. It
// logs and returns "", which fails that app's signing the same way an
// unsealable mode=database key does.
func FetchSecret(versionName string) string {
	if value, ok := cachedSecretValue(versionName); ok {
		return value
	}
	// One read per version; other versions are not held up.
	value, _, _ := secretFlight.Do(versionName, func() (any, error) {
		return readSecret(versionName), nil
	})
	return value.(string)
}

func readSecret(versionName string) string {
	if value, ok := cachedSecretValue(versionName); ok {
		return value
	}
	service, err := getSecretManager()
	if err != nil {
		log.Printf("Failed to read secret %s: %v", versionName, err)
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), secretAccessTimeout)
	defer cancel()
	value, err := accessSecretVersion(ctx, service, versionName)
	if err != nil {
		log.Printf("Failed to read secret %s: %v", versionName, err)
		return ""
	}
	secretCache.Store(versionName, cachedSecret{value: value, fetchedAt: time.Now()})
	return value
}

// ForgetSecret drops a cached secret version, so the next FetchSecret reads it
// again. For a caller that found the value unusable: a "latest" version
// corrected since would otherwise stay hidden for secretCacheTTL.
func ForgetSecret(versionName string) {
	secretCache.Delete(versionName)
}

func cachedSecretValue(versionName string) (string, bool) {
	entry, ok := secretCache.Load(versionName)
	if !ok {
		return "", false
	}
	cached := entry.(cachedSecret)
	return cached.value, time.Since(cached.fetchedAt) < secretCacheTTL
}

func accessSecretVersion(ctx context.Context, service *secretmanager.Service, versionName string) (string, error) {
	resp, err := service.Projects.Secrets.Versions.Access(versionName).Context(ctx).Do()
	if err != nil {
		return "", err
	}
	if resp.Payload == nil {
		return "", fmt.Errorf("secret version %s has no payload", versionName)
	}
	data, err := base64.StdEncoding.DecodeString(resp.Payload.Data)
	if err != nil {
		return "", fmt.Errorf("secret version %s payload is not base64: %w", versionName, err)
	}
	return string(data), nil
}

package gcp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"
	"xprem/internal/secretcache"

	"google.golang.org/api/googleapi"
	secretmanager "google.golang.org/api/secretmanager/v1"
)

const (
	secretCacheTTL      = 5 * time.Minute
	secretAccessTimeout = 10 * time.Second
)

var (
	secretManagerService *secretmanager.Service
	secretManagerErr     error
	initSecretManager    sync.Once

	// See secretcache for how long a value is served, and what happens while
	// Secret Manager does not answer.
	secretCache = secretcache.New(secretCacheTTL, readSecret, secretReadIsTransient)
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
	value, _ := secretCache.Get(versionName)
	return value
}

func ReadSecretWithoutRecordingFailure(versionName string) (string, error) {
	return secretCache.GetWithoutRecordingFailure(versionName)
}

// FetchFreshSecret reads one secret version from Secret Manager whatever the
// memo holds, for a caller that must not act on an old value.
func FetchFreshSecret(versionName string) (string, error) {
	return secretCache.Fresh(versionName)
}

func readSecret(versionName string) (string, error) {
	service, err := getSecretManager()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), secretAccessTimeout)
	defer cancel()
	return accessSecretVersion(ctx, service, versionName)
}

// secretReadIsTransient reports a failure known to be an outage: a read that
// timed out, no connection or one closed before the answer, a 5xx answer or
// throttling. Access denied or a deleted version are answers, not outages.
func secretReadIsTransient(err error) bool {
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) {
		return apiErr.Code >= http.StatusInternalServerError || apiErr.Code == http.StatusTooManyRequests
	}
	var connErr *net.OpError
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &connErr) {
		return true
	}
	// Only as the failure of the request itself: an empty answer that cannot
	// be decoded is an EOF too, and that one is an answer.
	var requestErr *url.Error
	return errors.As(err, &requestErr) && (errors.Is(requestErr.Err, io.EOF) || errors.Is(requestErr.Err, io.ErrUnexpectedEOF))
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

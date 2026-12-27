package objectstore

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestS3DeletePrefixReportsKeysTheStoreRefused(t *testing.T) {
	const listed = "<Contents><Key>app/main/1/200/file</Key></Contents>"
	var deletes int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, "<ListBucketResult>"+strings.Repeat(listed, 1001)+"</ListBucketResult>")
			return
		}
		deletes++
		if deletes == 1 {
			_, _ = io.WriteString(w, "<DeleteResult><Error><Key>app/main/1/200/locked</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error></DeleteResult>")
			return
		}
		_, _ = io.WriteString(w, "<DeleteResult></DeleteResult>")
	}))
	defer server.Close()
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_BASE_ENDPOINT", server.URL)
	t.Setenv("AWS_S3_FORCE_PATH_STYLE", "true")

	err := Open(ModeS3, "bucket").DeletePrefix(context.Background(), "app/main/1/200/")

	require.ErrorContains(t, err, "app/main/1/200/locked: AccessDenied")
	assert.Equal(t, 2, deletes, "a refused key kept the next batch from being deleted")
}

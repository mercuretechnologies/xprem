package objectstore

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testS3Client(url string) *s3.Client {
	return s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: awssdk.String(url),
		UsePathStyle: true,
		Credentials:  awssdk.AnonymousCredentials{},
	})
}

func TestS3DeleteReportsTheKeysTheStoreRefused(t *testing.T) {
	answers := []string{
		"<DeleteResult><Error><Key>locked</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error></DeleteResult>",
		"<DeleteResult></DeleteResult>",
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, answers[0])
		answers = answers[1:]
	}))
	defer server.Close()
	client := testS3Client(server.URL)

	keys := make([]string, 1001)
	for i := range keys {
		keys[i] = strconv.Itoa(i)
	}

	failures := deleteS3Objects(context.Background(), client, "bucket", keys)

	require.Len(t, failures, 1)
	assert.ErrorContains(t, failures["locked"], "AccessDenied")
	assert.Empty(t, answers, "a refused key kept the next batch from being deleted")
}

func TestS3WithoutRetriesReportsADeleteLeftWithoutAnAnswer(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		if requests == 1 {
			panic(http.ErrAbortHandler)
		}
		_, _ = io.WriteString(w, "<DeleteResult></DeleteResult>")
	}))
	defer server.Close()

	failures := deleteS3Objects(context.Background(), testS3Client(server.URL), "bucket", []string{"key"}, withoutS3Retries)

	assert.Error(t, failures["key"])
}

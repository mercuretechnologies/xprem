package objectstore

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
	client := s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: awssdk.String(server.URL),
		UsePathStyle: true,
		Credentials:  awssdk.AnonymousCredentials{},
	})

	err := deleteS3Objects(context.Background(), client, "bucket", make([]string, 1001))

	require.ErrorContains(t, err, "1 of 1001 objects not deleted, first locked: AccessDenied")
	assert.Empty(t, answers, "a refused key kept the next batch from being deleted")
}

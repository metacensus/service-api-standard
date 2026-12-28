//go:build integration

// Package s3test gives integration tests an S3 bucket. One versitygw
// container, which honours If-None-Match on PutObject as the files bucket
// does, starts per test binary; Bucket makes a new bucket in it per test.
// Nothing stops the container: testcontainers' Ryuk reaper removes it when the
// test process exits.
package s3test

import (
	"context"
	"crypto/rand"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	image  = "versity/versitygw:v1.12.0"
	port   = "7070/tcp"
	access = "test"
	secret = "test-secret"
)

var (
	once      sync.Once
	container testcontainers.Container
	client    *s3.Client
	startErr  error

	logsOnce sync.Once
)

// Bucket returns a client and the name of a new, empty bucket.
func Bucket(t *testing.T) (*s3.Client, string) {
	t.Helper()
	once.Do(func() { startErr = boot() })
	if startErr != nil {
		t.Fatalf("s3test: %v", startErr)
	}
	t.Cleanup(func() {
		if t.Failed() {
			logsOnce.Do(func() { printLogs(t) })
		}
	})
	bucket := "files-" + strings.ToLower(rand.Text())
	if _, err := client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatalf("s3test: create bucket: %v", err)
	}
	return client, bucket
}

func boot() error {
	ctx := context.Background()
	var err error
	container, err = testcontainers.Run(ctx, image,
		testcontainers.WithEnv(map[string]string{"ROOT_ACCESS_KEY": access, "ROOT_SECRET_KEY": secret}),
		testcontainers.WithEntrypoint("sh", "-c", "mkdir -p /tmp/gw && exec versitygw --port :7070 posix /tmp/gw"),
		testcontainers.WithExposedPorts(port),
		testcontainers.WithWaitStrategy(wait.ForListeningPort(port)),
	)
	if err != nil {
		return err
	}
	endpoint, err := container.PortEndpoint(ctx, port, "http")
	if err != nil {
		return err
	}
	client = s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(endpoint),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(access, secret, ""),
	})
	return nil
}

// printLogs writes the container's recent output.
func printLogs(t *testing.T) {
	r, err := container.Logs(context.Background())
	if err != nil {
		return
	}
	defer r.Close()
	b, _ := io.ReadAll(r) //nolint:errcheck,forbidigo // the logs are a best-effort diagnostic, read whole for a failing test
	if len(b) > 4096 {
		b = b[len(b)-4096:]
	}
	t.Logf("versitygw container logs (tail):\n%s", b)
}
